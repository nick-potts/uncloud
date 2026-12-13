package firewall

import "fmt"

// ConfigureIptablesChains is a stub for Darwin.
func ConfigureIptablesChains(wgPort int) error {
	return fmt.Errorf("not supported on Darwin")
}

// CleanupIptablesChains is a stub for Darwin.
func CleanupIptablesChains() error {
	return fmt.Errorf("not supported on Darwin")
}
