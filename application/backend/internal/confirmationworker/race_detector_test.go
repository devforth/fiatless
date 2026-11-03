//go:build race

package confirmationworker

func init() { raceDetector = true }
