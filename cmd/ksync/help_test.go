package main

import (
	"regexp"
	"testing"
)

var exampleFlag = regexp.MustCompile(`--[a-z][a-z-]*`)

var helpRef = regexp.MustCompile(`ksync help ([a-z]+)`)

func TestHelpCrossReferencesResolve(t *testing.T) {
	root := newRootCmd()
	topics := map[string]bool{}
	corpus := root.Long
	for _, cmd := range root.Commands() {
		if cmd.GroupID == groupTopics {
			topics[cmd.Name()] = true
		}
		corpus += "\n" + cmd.Long + "\n" + cmd.Example
	}
	if len(topics) != 5 {
		t.Errorf("expected 5 concept topics, got %d", len(topics))
	}
	for _, m := range helpRef.FindAllStringSubmatch(corpus, -1) {
		if !topics[m[1]] {
			t.Errorf("help prose references 'ksync help %s', which is not a registered topic", m[1])
		}
	}
}

func TestCommandExamplesReferenceRealFlags(t *testing.T) {
	for _, cmd := range newRootCmd().Commands() {
		if cmd.Example == "" {
			continue
		}
		for _, tok := range exampleFlag.FindAllString(cmd.Example, -1) {
			name := tok[len("--"):]
			if cmd.Flags().Lookup(name) == nil {
				t.Errorf("%s example references --%s, which is not a flag on that command", cmd.Name(), name)
			}
		}
	}
}
