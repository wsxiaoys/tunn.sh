package dial

import (
	"io"
	"log"
	"sync"

	"tunn.sh/internal/env"
)

var quietStdLogOnce sync.Once

// QuietStdLog silences the standard logger once unless TUNN_DEBUG is true, so
// quic-go's UDP buffer-size advisory does not pollute stderr in embedded
// callers (dialbridge, socks).
func QuietStdLog() {
	quietStdLog(&quietStdLogOnce)
}

func quietStdLog(once *sync.Once) {
	once.Do(func() {
		if !env.Bool("TUNN_DEBUG", false) {
			log.SetOutput(io.Discard)
		}
	})
}
