// Package buildinfo carries the release version and commit stamped at
// build time via -ldflags. It lives outside cmd/nookcode so every
// package (tools, llm, ...) can report the same version.
package buildinfo

var (
	Version = "dev"
	Commit  = ""
)

// UserAgent is the User-Agent sent on outbound HTTP requests.
func UserAgent() string {
	return "nookcode/" + Version
}
