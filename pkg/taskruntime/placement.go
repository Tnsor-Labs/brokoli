// Package taskruntime decides which worker may run a task bundle, and holds the
// record of what was run (ADR-033 sections 4 and 5).
//
// What a job needs and what a worker has are lists of tags, which is what every
// job queue passes on. A worker with a tag of the same text satisfies a tag,
// apart from the one that says which payloads a bundle has: Missing knows that a
// worker needs to run only one of them.
package taskruntime

import (
	"net/url"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

const (
	// Capability is the tag of a worker that runs task bundles.
	Capability = "task-runtime-v1"

	platformPrefix = "platform:"     // + os/arch, of a worker
	payloadsPrefix = "task-payload:" // + class[range]@os/arch, more of them with "|", of a job
	anyPlatform    = "any/any"
)

// ClassCapability is the tag of a worker that has the runtime class, such as
// "task-runtime-v1:node".
func ClassCapability(class string) string { return Capability + ":" + class }

// Offered returns the tags of a worker on a platform. versions has the version
// that each of its runtime classes reports, such as "Python 3.12.3".
func Offered(goos, goarch string, versions map[string]string) []string {
	if len(versions) == 0 {
		return nil
	}
	tags := []string{Capability, platformPrefix + platform(goos, goarch)}
	for class, reported := range versions {
		tags = append(tags, ClassCapability(class))
		if version := taskbundlev2.VersionIn(reported); version != "" {
			tags = append(tags, ClassCapability(class)+"="+version)
		}
	}
	slices.Sort(tags)
	return tags
}

// Required returns the tags of a job that runs a bundle.
//
// A bundle with a choice of runtimes, or for one platform or a range of
// versions, gets a tag with its payloads. A worker or a queue from before that
// tag does not know it, so the other bundles go without.
func Required(m *taskbundlev2.Manifest) []string {
	tags := []string{Capability}
	if m == nil || len(m.Payloads) == 0 {
		return tags
	}
	plain, choice := true, false
	payloads := make([]string, len(m.Payloads))
	for i, p := range m.Payloads {
		on := platform(p.OS, p.Arch)
		payloads[i] = p.Runtime + strings.Join(strings.Fields(p.Requires), "") + "@" + on
		plain = plain && p.Requires == "" && on == anyPlatform
		choice = choice || p.Runtime != m.Payloads[0].Runtime
	}
	if !choice {
		tags = append(tags, ClassCapability(m.Payloads[0].Runtime))
	}
	if choice || !plain {
		tags = append(tags, payloadsPrefix+strings.Join(payloads, "|"))
	}
	return tags
}

// Missing returns the tags of required that a worker with the tags offered does
// not satisfy.
func Missing(required, offered []string) []string {
	var missing []string
	for _, tag := range required {
		if slices.Contains(offered, tag) {
			continue
		}
		payloads, ok := strings.CutPrefix(tag, payloadsPrefix)
		if !ok || !slices.ContainsFunc(strings.Split(payloads, "|"), func(payload string) bool { return runs(payload, offered) }) {
			missing = append(missing, tag)
		}
	}
	return missing
}

// runs reports whether a worker can run a payload of a job's tag. One that does
// not say its platform or the version of its runtime is from before those tags:
// it gets the job, as it did then, and checks the payload itself.
func runs(payload string, offered []string) bool {
	runtime, on, _ := strings.Cut(payload, "@")
	class, requires := runtime, ""
	if i := strings.IndexAny(runtime, "<>"); i >= 0 {
		class, requires = runtime[:i], runtime[i:]
	}
	if !slices.Contains(offered, ClassCapability(class)) {
		return false
	}
	if host, ok := valueOf(platformPrefix, offered); ok && !platformFits(on, host) {
		return false
	}
	version, ok := valueOf(ClassCapability(class)+"=", offered)
	return !ok || (&taskbundlev2.Payload{Runtime: class, Requires: requires}).CheckVersion(version) == nil
}

func valueOf(prefix string, tags []string) (string, bool) {
	for _, tag := range tags {
		if value, ok := strings.CutPrefix(tag, prefix); ok {
			return value, true
		}
	}
	return "", false
}

// platform writes a platform so that nothing in it can be taken for a part of
// the tag around it.
func platform(goos, goarch string) string {
	return url.PathEscape(orAny(goos)) + "/" + url.PathEscape(orAny(goarch))
}

func orAny(s string) string {
	if s == "" {
		return "any"
	}
	return s
}

func platformFits(payload, host string) bool {
	payloadOS, payloadArch, _ := strings.Cut(payload, "/")
	hostOS, hostArch, _ := strings.Cut(host, "/")
	return (payloadOS == "any" || payloadOS == hostOS) && (payloadArch == "any" || payloadArch == hostArch)
}
