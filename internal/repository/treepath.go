package repository

import (
	"path"
	"strings"
)

const rootPath = "/"

func entryPath(parentPath, name string) string {
	return strings.TrimSuffix(parentPath, rootPath) + rootPath + name
}

func isDescendantPath(child, ancestor string) bool {
	return child != ancestor && strings.HasPrefix(child, entryPath(ancestor, ""))
}

func ancestorPaths(folderPath string) []string {
	if folderPath == "" || folderPath == rootPath {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(path.Clean(folderPath), rootPath), rootPath)
	paths := []string{rootPath}
	for _, part := range parts[:len(parts)-1] {
		paths = append(paths, entryPath(paths[len(paths)-1], part))
	}
	return paths
}
