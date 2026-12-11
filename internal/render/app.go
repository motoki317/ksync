package render

import "github.com/motoki317/ksync/internal/config"

func (r *Renderer) RenderApp(app config.App, lookup func(string) (string, bool)) (*Result, error) {
	res, err := r.Render(app.Path, app.ClientRender)
	if err != nil {
		return nil, err
	}
	if err := res.ApplyPatches(app.Patches, lookup); err != nil {
		return nil, err
	}
	return res, nil
}

func (r *Renderer) PrepareDeploy(app config.App, lookup func(string) (string, bool), images []Image, observe func(string, map[string]bool)) (*Result, error) {
	res, err := r.RenderApp(app, lookup)
	if err != nil {
		return nil, err
	}
	// Dependency tracking needs the patched repository, not the name supplied by an override.
	if observe != nil {
		observe(app.Name, res.ReferencedRepos())
	}
	if len(images) > 0 {
		if err := res.SetImages(images); err != nil {
			return nil, err
		}
	}
	return res, nil
}
