//go:build !windows && !linux && !darwin

package scanner

func classifyDrive(rootPath string) (DriveClass, int) {
	return DriveDefault, workersDefault
}
