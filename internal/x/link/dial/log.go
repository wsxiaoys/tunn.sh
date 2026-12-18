package dial

import (
	"io"
	"log"
	"sync"
)

var quietStdLogOnce sync.Once

// QuietStdLog silences the standard logger once unless debug is true (or
// DebugEnabled() is true), so quic-go's UDP buffer-size advisory does not
// pollute stderr in embedded callers (dialbridge, socks).
func QuietStdLog(debug bool) {
	quietStdLog(&quietStdLogOnce, debug)
}

func quietStdLog(once *sync.Once, debug bool) {
	once.Do(func() {
		if !debug && !DebugEnabled() {
			log.SetOutput(io.Discard)
		}
	})
}
