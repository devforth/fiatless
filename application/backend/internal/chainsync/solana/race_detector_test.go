//go:build race

package solana

func init() { raceDetector = true }
