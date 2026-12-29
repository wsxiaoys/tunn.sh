package dial

import "strconv"

const quicGoDisableGSOEnv = "QUIC_GO_DISABLE_GSO"

// applyAndroidGSOGuard guarantees quic-go's UDP GSO (UDP_SEGMENT) kill-switch
// is enabled in the process environment. It returns true when it wrote the
// variable, or false when the variable was already set to a true boolean value.
//
// Source audit of github.com/quic-go/quic-go v0.67.0 on GOOS=android:
//   - internal/udp/conn_linux.go carries `//go:build linux` (satisfied by
//     GOOS=android) and internal/udp/conn_oob.go carries `//go:build darwin ||
//     linux || freebsd`.
//   - internal/udp/conn_linux.go init() only populates kernelVersionMajor; it
//     does NOT read or cache QUIC_GO_DISABLE_GSO.
//   - isGSOEnabled(conn) (conn_linux.go:74-89) is called lazily from newConn()
//     (conn_oob.go:131) inside (*quic.Transport).init() -> udp.Wrap(t.Conn)
//     (transport.go:391), evaluating os.Getenv("QUIC_GO_DISABLE_GSO") before
//     probing unix.UDP_SEGMENT.
//   - On Android 11+/GKI kernels (Linux 5.x/6.x), getsockopt(UDP_SEGMENT) and
//     sendmsg() succeed, so quic-go enables GSO and send_conn.go's synchronous
//     EIO fallback (IsGSOError) never triggers when cellular RMNET/modem paths
//     silently blackhole multi-segment GSO bursts under sustained uploads.
//
// Because quic-go reads QUIC_GO_DISABLE_GSO lazily at transport init rather
// than in its package init(), gso_android.go's init() runs strictly before
// any quic.Transport can be wrapped, disabling only UDP_SEGMENT GSO on Android
// while preserving oobConn (recvmmsg batching, IP_PKTINFO, ECN, DF/DPLPMTUD)
// and leaving non-Android Linux GSO untouched.
func applyAndroidGSOGuard(lookupEnv func(string) (string, bool), setenv func(string, string) error) bool {
	if v, ok := lookupEnv(quicGoDisableGSOEnv); ok {
		if disabled, err := strconv.ParseBool(v); err == nil && disabled {
			return false
		}
	}
	_ = setenv(quicGoDisableGSOEnv, "true")
	return true
}
