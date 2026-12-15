//go:build windows

package setup

import "golang.org/x/sys/windows"

func isCurrentProcessAdmin() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
