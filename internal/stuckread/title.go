package stuckread

import (
	"path"
	"strings"
)

func Title(p string) string {
	if rest, ok := strings.CutPrefix(p, "/mnt/decypharr/__all__/"); ok {
		if folder, _, nested := strings.Cut(rest, "/"); nested {
			return folder
		}
	}
	if rest, ok := strings.CutPrefix(p, "/data/downloads/"); ok {
		if category, inside, nested := strings.Cut(rest, "/"); nested {
			name, _, _ := strings.Cut(inside, "/")
			return name + " [" + category + "]"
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
