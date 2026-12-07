//go:build !linux

package system

func processStartToken(int32) (string, error) { return "", ErrProcessControlUnsupported }
func openProcessHandle(ProcessIdentity) (processHandle, error) {
	return nil, ErrProcessControlUnsupported
}

func processControlCapability() (bool, string) { return false, ErrProcessControlUnsupported.Error() }
