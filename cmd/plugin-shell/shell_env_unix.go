//go:build !windows

package main

func defaultShellPath() string { return "/usr/local/bin:/usr/bin:/bin" }

func appendPlatformShellEnv(env []string, _, _ string) []string {
	return append(env, "LC_ALL=C", "LANG=C")
}

func appendPlatformWorkerEnv(env []string) []string {
	return append(env, "LC_ALL=C")
}
