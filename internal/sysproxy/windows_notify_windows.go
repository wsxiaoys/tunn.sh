//go:build windows

package sysproxy

import "golang.org/x/sys/windows"

const (
	internetOptionSettingsChanged = 39
	internetOptionRefresh         = 37
)

var (
	wininetDLL         = windows.NewLazySystemDLL("wininet.dll")
	internetSetOptionW = wininetDLL.NewProc("InternetSetOptionW")
)

// notifyWinInet broadcasts that Internet Settings changed so running browsers
// pick up the new or cleared AutoConfigURL immediately.
func notifyWinInet() {
	if err := internetSetOptionW.Find(); err != nil {
		return
	}
	_, _, _ = internetSetOptionW.Call(0, internetOptionSettingsChanged, 0, 0)
	_, _, _ = internetSetOptionW.Call(0, internetOptionRefresh, 0, 0)
}
