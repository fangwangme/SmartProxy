// Package version holds the single release version of the service.
package version

// Version is the released version. The launcher and the test-version marker
// build their display strings from it; nothing else may hard-code a version.
const Version = "3.3.8"

// Display appends the worktree test marker described by
// docs/specs/service-runtime.md section 12.
func Display(test bool) string {
	if test {
		return Version + " (test)"
	}
	return Version
}
