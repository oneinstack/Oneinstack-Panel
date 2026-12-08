//go:build linux

package website

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// atomicWritePreservedMainConfig adds the managed-vhost include without
// replacing the owner's ACLs, extended attributes or SELinux label. Any
// unsupported preservation leaves the existing main configuration in place.
func atomicWritePreservedMainConfig(directory, target string, data []byte) error {
	fd, err := unix.Open(target, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open original Web server main config: %w", err)
	}
	defer unix.Close(fd)
	var original unix.Stat_t
	if err := unix.Fstat(fd, &original); err != nil {
		return err
	}
	if original.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("Web server main config is not a regular file")
	}
	attributes, err := readMainConfigXattrs(fd)
	if err != nil {
		return fmt.Errorf("read original Web server config attributes: %w", err)
	}
	temporary, err := os.CreateTemp(directory, ".oneinstack-web-main-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	if _, err := temporary.Write(data); err != nil {
		return err
	}
	destinationFD := int(temporary.Fd())
	var destination unix.Stat_t
	if err := unix.Fstat(destinationFD, &destination); err != nil {
		return err
	}
	if destination.Uid != original.Uid || destination.Gid != original.Gid {
		if err := unix.Fchown(destinationFD, int(original.Uid), int(original.Gid)); err != nil {
			return fmt.Errorf("preserve Web server main config owner: %w", err)
		}
	}
	if err := unix.Fchmod(destinationFD, original.Mode&07777); err != nil {
		return err
	}
	inherited, err := readMainConfigXattrs(destinationFD)
	if err != nil {
		return err
	}
	for name := range inherited {
		if _, exists := attributes[name]; !exists {
			if err := unix.Fremovexattr(destinationFD, name); err != nil {
				return fmt.Errorf("remove inherited Web server config attribute %s: %w", name, err)
			}
		}
	}
	for name, value := range attributes {
		if err := unix.Fsetxattr(destinationFD, name, value, 0); err != nil {
			return fmt.Errorf("preserve Web server config attribute %s: %w", name, err)
		}
	}
	actual, err := readMainConfigXattrs(destinationFD)
	if err != nil {
		return err
	}
	if len(actual) != len(attributes) {
		return errors.New("Web server main config attribute preservation is incomplete")
	}
	for name, value := range attributes {
		if actualValue, exists := actual[name]; !exists || !bytes.Equal(actualValue, value) {
			return fmt.Errorf("Web server main config attribute %s changed", name)
		}
	}
	if err := unix.Fstat(destinationFD, &destination); err != nil {
		return err
	}
	if destination.Uid != original.Uid || destination.Gid != original.Gid || destination.Mode&07777 != original.Mode&07777 {
		return errors.New("Web server main config permissions changed during preservation")
	}
	var current unix.Stat_t
	if err := unix.Lstat(target, &current); err != nil {
		return err
	}
	if current.Dev != original.Dev || current.Ino != original.Ino || current.Ctim != original.Ctim {
		return errors.New("Web server main config changed during managed-vhost preparation")
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), target); err != nil {
		return err
	}
	if directoryHandle, err := os.Open(directory); err == nil {
		_ = directoryHandle.Sync()
		_ = directoryHandle.Close()
	}
	return nil
}

func readMainConfigXattrs(fd int) (map[string][]byte, error) {
	attributes := make(map[string][]byte)
	size, err := unix.Flistxattr(fd, nil)
	if errors.Is(err, unix.ENOTSUP) {
		return attributes, nil
	}
	if err != nil {
		return nil, err
	}
	if size > 1048576 {
		return nil, errors.New("Web server config attribute names exceed the safe limit")
	}
	names := make([]byte, size)
	n, err := unix.Flistxattr(fd, names)
	if err != nil {
		return nil, err
	}
	if n > len(names) {
		return nil, errors.New("Web server config attributes changed while reading")
	}
	for _, rawName := range bytes.Split(names[:n], []byte{0}) {
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		size, err := unix.Fgetxattr(fd, name, nil)
		if err != nil {
			return nil, err
		}
		if size > 1048576 {
			return nil, errors.New("Web server config attribute value exceeds the safe limit")
		}
		value := make([]byte, size)
		n, err := unix.Fgetxattr(fd, name, value)
		if err != nil {
			return nil, err
		}
		if n > len(value) {
			return nil, errors.New("Web server config attribute changed while reading")
		}
		attributes[name] = value[:n]
	}
	return attributes, nil
}
