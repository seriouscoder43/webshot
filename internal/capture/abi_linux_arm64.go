package capture

func architectureCalls() []uintptr {
	return nil
}

// checkX32 completes the shared check on arm64. CheckABI already runs the ARM
// compatibility executable for this architecture.
func checkX32() error {
	return nil
}
