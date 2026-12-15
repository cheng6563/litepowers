//go:build windows

package trash

import (
	"testing"

	"github.com/cheng6563/litepowers/internal/logx"
)

func TestProtectedAndUNCPathsRejected(t *testing.T) {
	home := `C:\Users\alice`
	protected := []string{
		`C:\`,
		`\\?\C:\`,
		`C:\Windows\System32`,
		`C:\Users`,
		`C:\Users\bob`,
		`C:\Users\bob.`,
		`C:\Users\alice\`,
	}
	for _, p := range protected {
		if !isProtectedWindowsPath(p, home) {
			t.Fatalf("应拦截受保护路径 %q", p)
		}
	}
	if isProtectedWindowsPath(`C:\Users\alice\temp\demo.txt`, home) {
		t.Fatal("普通子文件不应被误判为受保护路径")
	}

	res := Move([]string{`\\server\share\demo.txt`}, logx.New(t.TempDir()))
	if res.ExitCode != 1 || len(res.Results) != 1 || res.Results[0].OK {
		t.Fatalf("UNC 路径应被拒绝，实际：%+v", res)
	}
}
