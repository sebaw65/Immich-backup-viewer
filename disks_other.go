//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func freeSpace(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), nil
}

// disks lists the home folder and the places where macOS and Linux mount other disks.
func disks() []folder {
	list := []folder{}
	add := func(name, path string) {
		free, err := freeSpace(path)
		if err == nil && isDir(path) {
			list = append(list, folder{Name: name, Path: path, Free: free})
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home, home)
		user := filepath.Base(home)
		for _, parent := range []string{"/Volumes", "/media/" + user, "/run/media/" + user, "/mnt"} {
			ents, _ := os.ReadDir(parent)
			for _, e := range ents {
				if !strings.HasPrefix(e.Name(), ".") {
					add(filepath.Join(parent, e.Name()), filepath.Join(parent, e.Name()))
				}
			}
		}
	}
	add("/", "/")
	return list
}
