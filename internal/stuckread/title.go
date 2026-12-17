package stuckread

import (
	"path"
	"strings"
)

func Title(p string) string {
	for _, root := range []struct {
		prefix string
		skip   int
	}{{"/mnt/decypharr/__all__/", 0}, {"/data/downloads/", 1}} {
		rest, ok := strings.CutPrefix(p, root.prefix)
		if !ok {
			continue
		}
		parts := strings.Split(rest, "/")
		if len(parts) >= root.skip+2 {
			return parts[root.skip]
		}
	}
	return path.Base(p)
}

func Mount(p string) string {
	for _, root := range []struct {
		prefix string
		mount  string
	}{
		{"/mnt/decypharr/__all__/", "/mnt/decypharr/__all__"},
		{"/mnt/decypharr/", "/mnt/decypharr"},
		{"/data/downloads/", "/data/downloads"},
	} {
		if strings.HasPrefix(p, root.prefix) {
			return root.mount
		}
	}
	return ""
}

func MountTitle(mount string) string {
	return "Mount: " + mount
}
