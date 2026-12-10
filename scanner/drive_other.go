//go:build !windows && !linux && !darwin

package scanner

func classifyDrive(rootPath string) (driveClass, int) {
	return driveDefault, workersDefault
}
