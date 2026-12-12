package plugins

// Running the `spec` command of an uninstalled payload directory. The community
// build CI derives a plugin's node types from the plugin itself (ADR-016: the
// manifest must agree with spec), rather than trusting a hand-written list, so
// it needs to run spec on a freshly built payload before a manifest exists.
//
// This constructs a throwaway single-payload manifest from the runtime class
// and entrypoint, resolves the interpreter (or native entrypoint) exactly as
// installation would, and runs the plugin's spec from the payload directory.

import (
	"context"
	"fmt"
	"runtime"
	"time"
)

// specDeriveTimeout bounds a derive-time spec probe.
const specDeriveTimeout = 30 * time.Second

// RunPayloadSpec runs the `spec` command of the payload in payloadDir and
// returns the plugin's raw spec output (a single JSON object carrying name,
// version, node types, and config schema). runtimeClass is one of
// native|python|node|jvm; entrypoint is relative to payloadDir; requires maps a
// runtime name to a version constraint (e.g. {"python": ">=3.9"}). The payload's
// runtime must be available on this host — for native, the host must match the
// payload's platform.
func RunPayloadSpec(ctx context.Context, payloadDir, runtimeClass, entrypoint string, args []string, requires map[string]string) ([]byte, error) {
	if !knownRuntimes[runtimeClass] {
		return nil, fmt.Errorf("unknown runtime class %q", runtimeClass)
	}
	if entrypoint == "" {
		return nil, fmt.Errorf("entrypoint is required")
	}
	p := Payload{
		Runtime:    runtimeClass,
		Entrypoint: entrypoint,
		Args:       args,
		Requires:   requires,
	}
	if runtimeClass == RuntimeNative {
		// Native payloads are platform-specific; spec runs only on a host
		// matching the build. Interpreted runtimes are platform-independent.
		p.OS = runtime.GOOS
		p.Arch = runtime.GOARCH
	} else {
		p.OS = "any"
		p.Arch = "any"
	}

	resolved, reason := resolvePayload(&p)
	if reason != "" {
		return nil, fmt.Errorf("cannot run %s payload on this host: %s", runtimeClass, reason)
	}

	m := &Manifest{Binary: resolved.Binary, Args: resolved.Args}
	m.dir = payloadDir
	runner := NewRunner(m, specDeriveTimeout)
	out, err := runner.Spec(ctx)
	if err != nil {
		return nil, err
	}
	return out, nil
}
