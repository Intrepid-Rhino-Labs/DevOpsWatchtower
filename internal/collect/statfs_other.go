//go:build !linux && !(darwin && cgo)

package collect

import "errors"

func statfs(string) (FSStat, error) {
	return FSStat{}, errors.ErrUnsupported
}

// Supported says whether this build collects anything.
const Supported = false
