//go:build !windows

package setup

func isCurrentProcessAdmin() bool {
	return false
}
