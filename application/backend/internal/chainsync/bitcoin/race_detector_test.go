//go:build race

package bitcoin

func init() { raceDetector = true }
