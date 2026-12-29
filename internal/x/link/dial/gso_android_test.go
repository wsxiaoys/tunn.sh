//go:build android

package dial

import (
	"os"
	"strconv"
	"testing"
)

func TestAndroidInitDisablesQUICGSO(t *testing.T) {
	t.Parallel()
	if !platformDisableQUICGSO {
		t.Fatal("platformDisableQUICGSO = false on GOOS=android, want true")
	}
	v, ok := os.LookupEnv(quicGoDisableGSOEnv)
	if !ok {
		t.Fatalf("%s not set by android init()", quicGoDisableGSOEnv)
	}
	disabled, err := strconv.ParseBool(v)
	if err != nil || !disabled {
		t.Fatalf("%s = %q (err=%v), want true", quicGoDisableGSOEnv, v, err)
	}
}
