package runtime

import (
	"sync/atomic"
	"time"
)

// The count the trace switch asks for, as the network's source reads it.
var HeadCount = headCount

// The audit event of a block read without some transactions' internal transfers.
var RecordUntraced = recordUntraced

var sourceClockAhead atomic.Int64

func init() {
	sourceClock = func() time.Time { return time.Now().Add(time.Duration(sourceClockAhead.Load())) }
}

// PassTracePause ends a failed trace's pause of up to that long, on the clock every bundle's sources read.
func PassTracePause(pause time.Duration) { sourceClockAhead.Add(int64(pause)) }
