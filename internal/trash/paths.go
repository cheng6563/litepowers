package trash

import (
	"os"
	"path/filepath"
)

// absoluteEntry 解析父目录中的符号链接，同时保留最终目录项自身为符号链接时不解引用。
func absoluteEntry(path string) (string, error) {
	absolute := filepath.IsAbs(path)
	if !absolute && filepath.VolumeName(path) == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if len(path) != 0 && os.IsPathSeparator(path[0]) {
			path = filepath.VolumeName(cwd) + path
		} else {
			path = cwd + string(filepath.Separator) + path
		}
	} else if !absolute {
		var err error
		path, err = filepath.Abs(path)
		if err != nil {
			return "", err
		}
	}
	for len(path) > len(filepath.VolumeName(path))+1 && os.IsPathSeparator(path[len(path)-1]) {
		path = path[:len(path)-1]
	}
	parent, name := filepath.Split(path)
	if name == "." || name == ".." || name == "" {
		return filepath.EvalSymlinks(path)
	}
	base, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, name), nil
}
