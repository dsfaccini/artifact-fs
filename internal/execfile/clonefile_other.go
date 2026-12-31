//go:build !darwin

package execfile

import "errors"

func cloneFile(src, dst string) error {
	return errors.ErrUnsupported
}
