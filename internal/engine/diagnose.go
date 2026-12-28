package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
)

const (
	diagMaxPods      = 4
	diagMaxPodScan   = 20
	diagMaxEvents    = 4
	diagLogTailLines = 20
)

// Diagnose returns diagnostic lines, or nil when nothing is unhealthy. Pass a live
// context with its own deadline: events, pod status and logs need API reads.
func (e *Engine) Diagnose(ctx context.Context, app, namespace string, objects []*unstructured.Unstructured) []string {
	target := StampTracking(app, objects)
	if namespace != "" {
		fillDefaultNamespace(target, namespace, e.clusterCache.IsNamespaced)
	}
	isManaged := appManaged(app)
	lives, err := e.clusterCache.GetManagedLiveObjs(target, isManaged)
	if err != nil {
		return nil
	}
	unhealthy := unhealthyStatuses(lives)
	if len(unhealthy) == 0 {
		return nil
	}

	resources := make([]resourceDiag, 0, len(unhealthy))
	for _, rs := range unhealthy {
		rd := resourceDiag{status: rs}
		if rs.Kind != "Pod" {
			rd.events = displayEvents(e.recentEvents(ctx, rs.Kind, rs.Namespace, rs.Name), true)
		}
		resources = append(resources, rd)
	}

	related, controllers := e.relatedResources(keysOf(unhealthy))

	// FailedCreate can be the only warning when a controller cannot create any pods.
	for _, key := range controllers {
		c := statusFromKey(key)
		if evs := displayEvents(e.recentEvents(ctx, c.Kind, c.Namespace, c.Name), true); len(evs) > 0 {
			resources = append(resources, resourceDiag{status: c, events: evs})
		}
	}

	uninspected := 0
	if len(related) > diagMaxPodScan {
		// Each scanned pod costs live requests, even if its failure matches a replica already shown.
		uninspected = len(related) - diagMaxPodScan
		related = related[:diagMaxPodScan]
	}
	var pods []podDiag
	for _, key := range related {
		pods = append(pods, e.podDiag(ctx, key))
	}
	pods = dedupePods(pods)
	omittedModes := 0
	if len(pods) > diagMaxPods {
		omittedModes = len(pods) - diagMaxPods
		pods = pods[:diagMaxPods]
	}
	return formatDiagnostics(resources, pods, omittedModes, uninspected)
}

type resourceDiag struct {
	status ResourceStatus
	events []string
}

type podDiag struct {
	namespace, name string
	phase           string
	containers      []string
	events          []string
	logLabel        string
	logs            string
	dupes           int
}

func keysOf(ss []ResourceStatus) []kube.ResourceKey {
	keys := make([]kube.ResourceKey, len(ss))
	for i, s := range ss {
		keys[i] = s.key()
	}
	return keys
}

func (e *Engine) relatedResources(roots []kube.ResourceKey) (pods, controllers []kube.ResourceKey) {
	rootSet := make(map[kube.ResourceKey]bool, len(roots))
	for _, k := range roots {
		rootSet[k] = true
	}
	seen := map[kube.ResourceKey]bool{}
	e.clusterCache.IterateHierarchyV2(roots, func(r *cache.Resource, _ map[kube.ResourceKey]*cache.Resource) bool {
		key := r.ResourceKey()
		if seen[key] {
			return true
		}
		seen[key] = true
		switch {
		case r.Ref.Kind == "Pod":
			pods = append(pods, key)
		case !rootSet[key]:
			controllers = append(controllers, key)
		}
		return true // descend into children
	})
	sort.Slice(pods, func(i, j int) bool { return pods[i].String() < pods[j].String() })
	sort.Slice(controllers, func(i, j int) bool { return controllers[i].String() < controllers[j].String() })
	return pods, controllers
}

func statusFromKey(k kube.ResourceKey) ResourceStatus {
	return ResourceStatus{Group: k.Group, Kind: k.Kind, Namespace: k.Namespace, Name: k.Name}
}

// The cache lacks full manifests for controller-created pods, so read their status live.
func (e *Engine) podDiag(ctx context.Context, key kube.ResourceKey) podDiag {
	d := podDiag{namespace: key.Namespace, name: key.Name}
	pod, err := e.kclient.CoreV1().Pods(key.Namespace).Get(ctx, key.Name, metav1.GetOptions{})
	if err != nil {
		return d
	}
	d.phase = podPhase(pod)
	// A failing init container blocks app containers before they have useful logs.
	var logC string
	var logPrev bool
	for _, cs := range pod.Status.InitContainerStatuses {
		d.containers = append(d.containers, "init "+containerState(cs))
		if logC == "" && isProblemContainer(cs) {
			logC, logPrev = cs.Name, cs.RestartCount > 0
		}
	}
	appC, firstApp := "", ""
	var appPrev bool
	for _, cs := range pod.Status.ContainerStatuses {
		d.containers = append(d.containers, containerState(cs))
		if firstApp == "" {
			firstApp = cs.Name
		}
		if appC == "" && isProblemContainer(cs) {
			appC, appPrev = cs.Name, cs.RestartCount > 0
		}
	}
	if logC == "" {
		switch {
		case appC != "":
			logC, logPrev = appC, appPrev
		default:
			logC = firstApp
		}
	}

	rawEvents := e.recentEvents(ctx, "Pod", key.Namespace, key.Name)
	if logC != "" {
		d.logLabel, d.logs = e.bestLogs(ctx, key.Namespace, key.Name, logC, logPrev)
	}
	// An event can be the only clue when a pod never starts a container.
	haveSignal := len(d.containers) > 0 || d.logs != ""
	d.events = displayEvents(rawEvents, haveSignal)
	return d
}

func podPhase(pod *corev1.Pod) string {
	if pod.Status.Reason != "" {
		if msg := strings.TrimSpace(pod.Status.Message); msg != "" {
			return fmt.Sprintf("%s (%s: %s)", pod.Status.Phase, pod.Status.Reason, msg)
		}
		return fmt.Sprintf("%s (%s)", pod.Status.Phase, pod.Status.Reason)
	}
	return string(pod.Status.Phase)
}

// A waiting container's last termination can explain the crash behind CrashLoopBackOff.
func containerState(cs corev1.ContainerStatus) string {
	switch {
	case cs.State.Waiting != nil:
		s := fmt.Sprintf("%s: Waiting (%s)", cs.Name, cs.State.Waiting.Reason)
		if t := cs.LastTerminationState.Terminated; t != nil {
			s += fmt.Sprintf("; last: Terminated (%s, exit %d)", t.Reason, t.ExitCode)
		}
		return s
	case cs.State.Terminated != nil:
		t := cs.State.Terminated
		return fmt.Sprintf("%s: Terminated (%s, exit %d)", cs.Name, t.Reason, t.ExitCode)
	case cs.State.Running != nil:
		ready := "not ready"
		if cs.Ready {
			ready = "ready"
		}
		return fmt.Sprintf("%s: Running (%s, restarts %d)", cs.Name, ready, cs.RestartCount)
	default:
		return cs.Name + ": Unknown"
	}
}

// ContainerCreating and PodInitializing can be normal startup waits with no logs yet.
func isProblemContainer(cs corev1.ContainerStatus) bool {
	if w := cs.State.Waiting; w != nil {
		return w.Reason != "PodInitializing" && w.Reason != "ContainerCreating"
	}
	return cs.State.Terminated != nil ||
		(cs.State.Running != nil && !cs.Ready) || cs.RestartCount > 0
}

// After a restart, the previous instance has the crash logs. Use current logs if it has none.
func (e *Engine) bestLogs(ctx context.Context, ns, name, container string, restarted bool) (label, body string) {
	if restarted {
		if prev := e.podLogs(ctx, ns, name, container, true); prev != "" {
			return "logs (previous run)", prev
		}
	}
	return "logs", e.podLogs(ctx, ns, name, container, false)
}

// The kubelet can return a placeholder instead of the requested log.
func (e *Engine) podLogs(ctx context.Context, ns, name, container string, previous bool) string {
	tail := int64(diagLogTailLines)
	rc, err := e.kclient.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{
		Container: container,
		Previous:  previous,
		TailLines: &tail,
	}).Stream(ctx)
	if err != nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	var b strings.Builder
	sc := bufio.NewScanner(io.LimitReader(rc, 64*1024))
	for sc.Scan() {
		b.WriteString(sc.Text())
		b.WriteByte('\n')
	}
	body := strings.TrimRight(b.String(), "\n")
	if strings.HasPrefix(body, "unable to retrieve container logs") {
		return ""
	}
	return body
}

type eventInfo struct {
	warning bool
	reason  string
	message string
	count   int
	at      time.Time
}

// Names can repeat across kinds in the same namespace.
func (e *Engine) recentEvents(ctx context.Context, kind, ns, name string) []eventInfo {
	sel := fields.Set{
		"involvedObject.name": name,
		"involvedObject.kind": kind,
	}.AsSelector().String()
	list, err := e.kclient.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: sel, Limit: 50})
	if err != nil || len(list.Items) == 0 {
		return nil
	}
	out := make([]eventInfo, 0, len(list.Items))
	for _, ev := range list.Items {
		count := int(ev.Count)
		if count == 0 {
			count = 1
		}
		out = append(out, eventInfo{
			warning: ev.Type == corev1.EventTypeWarning,
			reason:  ev.Reason,
			message: strings.TrimSpace(ev.Message),
			count:   count,
			at:      eventTime(ev),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out
}

func displayEvents(evs []eventInfo, haveSignal bool) []string {
	var warnings []eventInfo
	for _, e := range evs {
		// The BackOff event repeats the backoff already shown in the container state.
		if e.warning && e.reason != "BackOff" {
			warnings = append(warnings, e)
		}
	}
	if len(warnings) == 0 {
		if haveSignal || len(evs) == 0 {
			return nil
		}
		return []string{formatEvent(evs[len(evs)-1])}
	}
	warnings = dedupeEvents(warnings)
	if len(warnings) > diagMaxEvents {
		warnings = warnings[len(warnings)-diagMaxEvents:]
	}
	out := make([]string, len(warnings))
	for i, e := range warnings {
		out[i] = formatEvent(e)
	}
	return out
}

// One pull failure can produce several warnings with the same reason.
// Keep the detailed message rather than just the repeated status.
func dedupeEvents(evs []eventInfo) []eventInfo {
	byMsg := map[string]*eventInfo{}
	for _, e := range evs {
		k := e.reason + "\x00" + normalizeMsg(e.message)
		if cur, ok := byMsg[k]; ok {
			cur.count += e.count
			if e.at.After(cur.at) {
				cur.at = e.at
			}
			if len(e.message) > len(cur.message) {
				cur.message = e.message
			}
			continue
		}
		c := e
		byMsg[k] = &c
	}
	byReason := map[string]*eventInfo{}
	for _, e := range byMsg {
		if cur, ok := byReason[e.reason]; !ok || len(e.message) > len(cur.message) {
			merged := *e
			if ok {
				merged.count += cur.count
				if cur.at.After(merged.at) {
					merged.at = cur.at
				}
			}
			byReason[e.reason] = &merged
		} else {
			cur.count += e.count
			if e.at.After(cur.at) {
				cur.at = e.at
			}
		}
	}
	out := make([]eventInfo, 0, len(byReason))
	for _, e := range byReason {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out
}

func formatEvent(e eventInfo) string {
	typ := "Normal"
	if e.warning {
		typ = "Warning"
	}
	line := fmt.Sprintf("%s %s: %s", typ, e.reason, e.message)
	if e.count > 1 {
		line += fmt.Sprintf(" (x%d)", e.count)
	}
	return line
}

var (
	hexRe     = regexp.MustCompile(`[0-9a-f]{8,}`)
	numRe     = regexp.MustCompile(`\d+`)
	restartRe = regexp.MustCompile(`restarts \d+`)
	uuidRe    = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

func normalizeMsg(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = hexRe.ReplaceAllString(s, "#")
	s = numRe.ReplaceAllString(s, "#")
	return s
}

// Creation time can precede the most recent occurrence of a repeated event.
func eventTime(ev corev1.Event) time.Time {
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp.Time
	}
	if !ev.EventTime.IsZero() {
		return ev.EventTime.Time
	}
	return ev.CreationTimestamp.Time
}

func dedupePods(pods []podDiag) []podDiag {
	var out []podDiag
	at := map[string]int{}
	for _, p := range pods {
		sig := p.signature()
		if i, ok := at[sig]; ok {
			out[i].dupes++
			continue
		}
		at[sig] = len(out)
		out = append(out, p)
	}
	return out
}

func (p podDiag) signature() string {
	parts := make([]string, 0, len(p.containers)+len(p.events))
	for _, c := range p.containers {
		s := strings.ReplaceAll(c, p.name, "POD")
		parts = append(parts, restartRe.ReplaceAllString(s, "restarts N"))
	}
	// Replica names, IDs and repeat counts can differ even when the warning is the same.
	for _, ev := range p.events {
		s := strings.ReplaceAll(ev, p.name, "POD")
		s = uuidRe.ReplaceAllString(s, "#")
		s = hexRe.ReplaceAllString(s, "#")
		s = numRe.ReplaceAllString(s, "#")
		parts = append(parts, s)
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

func formatDiagnostics(resources []resourceDiag, pods []podDiag, omittedModes, uninspected int) []string {
	var out []string
	for _, d := range resources {
		out = append(out, "  "+d.status.Line())
		for _, ev := range d.events {
			out = append(out, "      "+ev)
		}
	}
	for _, p := range pods {
		head := fmt.Sprintf("  pod %s/%s", p.namespace, p.name)
		if p.dupes > 0 {
			head += fmt.Sprintf(" (+%d more identical)", p.dupes)
		}
		if p.phase != "" {
			head += ": " + p.phase
		}
		out = append(out, head)
		for _, c := range p.containers {
			out = append(out, "      "+c)
		}
		for _, ev := range p.events {
			out = append(out, "      "+ev)
		}
		out = append(out, logBlock(p.logLabel, p.logs)...)
	}
	if omittedModes > 0 {
		noun := "failure mode"
		if omittedModes > 1 {
			noun += "s"
		}
		out = append(out, fmt.Sprintf("  (+%d more distinct %s not shown)", omittedModes, noun))
	}
	if uninspected > 0 {
		out = append(out, fmt.Sprintf("  (+%d related pods not inspected)", uninspected))
	}
	return out
}

func logBlock(label, body string) []string {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	out := []string{"      " + label + ":"}
	for _, ln := range strings.Split(body, "\n") {
		out = append(out, "        "+ln)
	}
	return out
}
