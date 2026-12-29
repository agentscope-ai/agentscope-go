// Package procgroup provides shared child-process isolation helpers: a new
// process group per command and whole-group kill on cancellation, so a
// timeout does not leave orphaned children (e.g. `sleep` under a shell)
// holding output pipes open. It is used by both the tool package and the
// sandbox backends; keeping it here avoids a tool->sandbox import cycle.
package procgroup
