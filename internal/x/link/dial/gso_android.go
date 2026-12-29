//go:build android

package dial

import "os"

const platformDisableQUICGSO = true

func init() {
	applyAndroidGSOGuard(os.LookupEnv, os.Setenv)
}
