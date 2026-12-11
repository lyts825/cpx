package toolchain

import (
	"fmt"
	"strconv"
	"strings"
	"syscall"
)

func checkHost(metadata *index) error {
	minimum := metadata.Source.MinimumHostMacOS
	if minimum == "" {
		return nil
	}
	current, err := syscall.Sysctl("kern.osproductversion")
	if err != nil {
		return fmt.Errorf("check host macOS version: %w", err)
	}
	minimumVersion, err := macOSVersion(minimum)
	if err != nil {
		return err
	}
	currentVersion, err := macOSVersion(current)
	if err != nil {
		return err
	}
	for i, expected := range minimumVersion {
		if currentVersion[i] > expected {
			return nil
		}
		if currentVersion[i] < expected {
			return fmt.Errorf("this toolchain requires macOS %s or newer, host is macOS %s", minimum, current)
		}
	}
	return nil
}

func macOSVersion(version string) ([3]uint64, error) {
	var result [3]uint64
	parts := strings.Split(version, ".")
	if len(parts) > len(result) {
		return result, fmt.Errorf("invalid macOS version %q", version)
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return result, fmt.Errorf("invalid macOS version %q", version)
		}
		result[i] = value
	}
	return result, nil
}
