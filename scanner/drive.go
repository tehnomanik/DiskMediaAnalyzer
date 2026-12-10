package scanner

import "runtime"

type driveClass uint8

const (
	driveDefault driveClass = iota
	driveNetwork
	driveHDD
	driveSSD
)

const (
	workersNetwork = 4 // SMB / NFS / AFP / SSHFS / remote mounts
	workersHDD     = 6 // Rotational hard drives
	workersDefault = 8 // Removable, optical, virtual, or unknown storage
)

func ssdWorkerCount() int {
	w := runtime.GOMAXPROCS(0) * 2
	if w < 8 {
		return 8
	}
	if w > 32 {
		return 32
	}
	return w
}

// RecommendedWorkers returns an appropriate worker count based on the underlying storage type:
// network shares -> 4, rotational HDD -> 6, SSD/NVMe -> clamp(2*GOMAXPROCS, 8, 32), fallback -> 8.
func RecommendedWorkers(rootPath string) int {
	_, workers := classifyDrive(rootPath)
	return workers
}
