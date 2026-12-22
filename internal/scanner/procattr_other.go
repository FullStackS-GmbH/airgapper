//go:build !unix

package scanner

import "os/exec"

// killProcessGroupOnCancel keeps exec's default cancellation, which kills the
// scanner process only; processes it started may outlive it. cmd.WaitDelay
// still bounds how long Scan waits for their output.
func killProcessGroupOnCancel(*exec.Cmd) {}
