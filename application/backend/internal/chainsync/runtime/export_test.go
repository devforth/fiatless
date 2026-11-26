package runtime

// The composed history lane, so a test can tell a rebuilt lane from the one composed at startup.
func (b *Bundle[O]) HistoryLane() *History { return b.currentHistory() }
