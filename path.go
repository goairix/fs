package fs

import (
	"strings"
)

// CleanPath 校验并规范化逻辑路径：
//   - 仅允许正斜杠 '/'，拒绝反斜杠 '\'、NUL 字节以及 '.' / '..' 路径段；
//   - 去除前导和尾随 '/' 并合并连续 '//'；
//   - 空路径或纯斜杠规范化为 ""（表示根目录）。
func CleanPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return "", &PathError{Op: "clean", Path: p, Err: ErrInvalidPath}
	}

	rawSegments := strings.Split(p, "/")
	cleaned := make([]string, 0, len(rawSegments))
	for _, seg := range rawSegments {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return "", &PathError{Op: "clean", Path: p, Err: ErrInvalidPath}
		}
		cleaned = append(cleaned, seg)
	}
	return strings.Join(cleaned, "/"), nil
}

// PathScope 封装驱动的 SubPath 作用域映射，保证所有外部入参与返回路径均不含 SubPath。
type PathScope struct {
	subPath string
}

// NewPathScope 创建并校验 SubPath 作用域。
func NewPathScope(subPath string) (PathScope, error) {
	cleaned, err := CleanPath(subPath)
	if err != nil {
		return PathScope{}, err
	}
	return PathScope{subPath: cleaned}, nil
}

// SubPath 返回规范化后的子路径（无前导和尾随斜杠）。
func (s PathScope) SubPath() string {
	return s.subPath
}

// ToBackend 将逻辑路径转换为带 SubPath 前缀的后端 key。
func (s PathScope) ToBackend(logicalPath string) (string, error) {
	cleaned, err := CleanPath(logicalPath)
	if err != nil {
		return "", err
	}
	if s.subPath == "" {
		return cleaned, nil
	}
	if cleaned == "" {
		return s.subPath, nil
	}
	return s.subPath + "/" + cleaned, nil
}

// ToBackendPrefix 将逻辑目录路径转换为以 "/" 结尾的后端前缀（根目录且无 SubPath 时返回 ""）。
func (s PathScope) ToBackendPrefix(dir string) (string, error) {
	backend, err := s.ToBackend(dir)
	if err != nil {
		return "", err
	}
	if backend == "" {
		return "", nil
	}
	return backend + "/", nil
}

// FromBackend 将后端 key 还原为逻辑路径；若 key 不属于当前 SubPath 作用域则返回 ("", false)。
func (s PathScope) FromBackend(backendKey string) (string, bool) {
	trimmed := strings.Trim(backendKey, "/")
	if s.subPath == "" {
		return trimmed, true
	}
	if trimmed == s.subPath {
		return "", true
	}
	prefix := s.subPath + "/"
	if !strings.HasPrefix(trimmed, prefix) {
		return "", false
	}
	return strings.TrimPrefix(trimmed, prefix), true
}
