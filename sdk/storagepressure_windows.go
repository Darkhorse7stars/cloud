//go:build windows

package cloud

import "golang.org/x/sys/windows"

func fsCapacity(target string) (free, total uint64, err error) {
	p, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return 0, 0, err
	}
	var avail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &totalBytes, &totalFree); err != nil {
		return 0, 0, err
	}
	return avail, totalBytes, nil
}
