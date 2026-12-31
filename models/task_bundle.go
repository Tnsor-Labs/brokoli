package models

import "slices"

// TaskBundleRef names the archive that a step runs, as the `task_bundle` in its
// config does: the digest of its content, and its format, which has digests of
// its own.
type TaskBundleRef struct {
	Digest string `json:"digest"`
	Format string `json:"format"`
}

// TaskBundles are the archives that a pipeline needs to run, each once, those of
// steps inside groups included. One that is named wrongly is among them, with
// what is there, so that whoever looks for it finds it missing.
func (p *Pipeline) TaskBundles() []TaskBundleRef {
	return appendTaskBundles(nil, p.Nodes)
}

func appendTaskBundles(refs []TaskBundleRef, nodes []Node) []TaskBundleRef {
	for _, n := range nodes {
		if raw, ok := n.Config["task_bundle"]; ok {
			var ref TaskBundleRef
			if m, ok := raw.(map[string]any); ok {
				ref.Digest, _ = m["digest"].(string)
				ref.Format, _ = m["format"].(string)
			}
			if !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
		}
		refs = appendTaskBundles(refs, n.Nodes)
	}
	return refs
}
