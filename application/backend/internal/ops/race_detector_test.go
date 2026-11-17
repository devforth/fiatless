//go:build race

package ops

func init() { raceDetector = true }
