package trash

import (
	"path/filepath"
	"testing"

	"github.com/cheng6563/litepowers/internal/logx"
)

func TestMoveValidationAndNonExistent(t *testing.T) {
	logger := logx.New(t.TempDir())
	empty := Move(nil, logger)
	if empty.ExitCode != 2 {
		t.Fatalf("空参数期望退出码 2，实际 %d", empty.ExitCode)
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist.txt")
	res := Move([]string{missing}, logger)
	if res.ExitCode != 1 || len(res.Results) != 1 || res.Results[0].OK {
		t.Fatalf("不存在文件期望退出码 1，实际 %+v", res)
	}
}
