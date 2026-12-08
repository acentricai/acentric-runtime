//go:build !unix

package ops

func cpuSeconds() (float64, bool) { return 0, false }
