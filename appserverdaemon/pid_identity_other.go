//go:build !linux && !darwin

package appserverdaemon

func readNativePIDProcessIdentity(uint32) (*ProcessIdentity, error) {
	return nil, nil
}

// linuxPIDProcessStartTimeFallback is Linux-only (Rust #65043).
func linuxPIDProcessStartTimeFallback(uint32) bool {
	return false
}

func matchNativePIDProcessIdentity(identity *ProcessIdentity, pid uint32) (bool, bool, bool, error) {
	return false, false, false, nil
}

func (b *PIDBackend) PromoteLegacyIdentity() error {
	return nil
}
