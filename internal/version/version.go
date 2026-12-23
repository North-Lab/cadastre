// Package version knows which version of Cadastre a binary is.
package version

import "runtime/debug"

// stamped is set by the linker in a build without the Git history, as Nix does it.
var stamped string

func String() string {
	if stamped != "" {
		return stamped
	}
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(unknown version)"
	}
	return info.Main.Version
}
