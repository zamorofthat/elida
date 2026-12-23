package storage

import "golang.org/x/sys/windows"

func (q *recoveryQueue) hasSpace() bool {
	path, err := windows.UTF16PtrFromString(q.dir)
	if err != nil {
		return false
	}
	var available uint64
	if err := windows.GetDiskFreeSpaceEx(path, &available, nil, nil); err != nil {
		return false
	}
	return q.aboveReserve(available, 1)
}
