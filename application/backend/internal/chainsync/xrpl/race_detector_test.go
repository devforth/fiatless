//go:build race

package xrpl

func init() { raceDetector = true }
