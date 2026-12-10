//go:build windows

package scanner

import (
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ioctlStorageQueryProperty        = 0x2D1400 // CTL_CODE(0x2D, 0x0500, METHOD_BUFFERED, FILE_ANY_ACCESS)
	storageDeviceSeekPenaltyProperty = 7
	propertyStandardQuery            = 0
)

type storagePropertyQuery struct {
	PropertyId           uint32
	QueryType            uint32
	AdditionalParameters [1]byte
}

type storageDeviceSeekPenaltyDescriptor struct {
	Version           uint32
	Size              uint32
	IncursSeekPenalty bool
}

func classifyDrive(rootPath string) (driveClass, int) {
	p := strings.TrimSpace(rootPath)
	if strings.HasPrefix(p, `\\?\UNC\`) ||
		(strings.HasPrefix(p, `\\`) && !strings.HasPrefix(p, `\\?\`) && !strings.HasPrefix(p, `\\.\`)) {
		return driveNetwork, workersNetwork
	}

	cleaned := strings.TrimPrefix(p, `\\?\`)
	vol := filepath.VolumeName(cleaned)
	if len(vol) != 2 || vol[1] != ':' {
		return driveDefault, workersDefault
	}

	rootPtr, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return driveDefault, workersDefault
	}

	switch windows.GetDriveType(rootPtr) {
	case windows.DRIVE_REMOTE:
		return driveNetwork, workersNetwork
	case windows.DRIVE_FIXED:
		if hasSeekPenalty, ok := querySeekPenalty(vol); ok {
			if hasSeekPenalty {
				return driveHDD, workersHDD
			}
			return driveSSD, ssdWorkerCount()
		}
		return driveDefault, workersDefault
	default:
		// DRIVE_REMOVABLE, DRIVE_CDROM, DRIVE_UNKNOWN, etc.
		return driveDefault, workersDefault
	}
}

func querySeekPenalty(vol string) (bool, bool) {
	devPath, err := windows.UTF16PtrFromString(`\\.\` + vol)
	if err != nil {
		return false, false
	}

	// Zero desired access allows metadata-only IOCTL queries without Administrator privileges.
	handle, err := windows.CreateFile(
		devPath,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return false, false
	}
	defer windows.CloseHandle(handle)

	query := storagePropertyQuery{
		PropertyId: storageDeviceSeekPenaltyProperty,
		QueryType:  propertyStandardQuery,
	}
	var desc storageDeviceSeekPenaltyDescriptor
	var bytesReturned uint32

	err = windows.DeviceIoControl(
		handle,
		ioctlStorageQueryProperty,
		(*byte)(unsafe.Pointer(&query)),
		uint32(unsafe.Sizeof(query)),
		(*byte)(unsafe.Pointer(&desc)),
		uint32(unsafe.Sizeof(desc)),
		&bytesReturned,
		nil,
	)
	if err != nil || bytesReturned < uint32(unsafe.Sizeof(desc)) {
		return false, false
	}
	return desc.IncursSeekPenalty, true
}
