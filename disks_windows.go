package main

import "golang.org/x/sys/windows"

func freeSpace(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(p, &free, nil, nil)
	return int64(free), err
}

// disks lists the drives that can be opened now, with their labels.
func disks() []folder {
	list := []folder{}
	mask, _ := windows.GetLogicalDrives()
	for i := range 26 {
		if mask&(1<<i) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		free, err := freeSpace(root)
		if err != nil { // for example an empty card reader
			continue
		}
		name := root[:2]
		label := make([]uint16, windows.MAX_PATH+1)
		if p, err := windows.UTF16PtrFromString(root); err == nil && windows.GetVolumeInformation(p, &label[0], uint32(len(label)), nil, nil, nil, nil, 0) == nil {
			if l := windows.UTF16ToString(label); l != "" {
				name += " " + l
			}
		}
		list = append(list, folder{Name: name, Path: root, Free: free})
	}
	return list
}
