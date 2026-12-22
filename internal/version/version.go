package version

// Version metadata populated at build time via -ldflags.
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildDate = "unknown"
)

// String returns a formatted one-line version string.
func String() string {
	return "repogo " + Version + " (" + Commit + ", " + BuildDate + ")"
}
