//go:build !linux

package website

// Keep the existing development-platform behavior; Linux deployments preserve
// their native ownership, ACLs and extended attributes before publishing.
func atomicWritePreservedMainConfig(directory, target string, data []byte) error {
	return atomicWriteConfig(directory, target, data)
}
