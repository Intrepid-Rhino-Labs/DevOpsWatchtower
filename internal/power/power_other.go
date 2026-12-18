//go:build !(darwin && cgo)

package power

import "context"

// Supported says whether Watch reports anything on this build.
const Supported = false

// Watch returns when ctx ends: there are no sleep notifications here.
func Watch(ctx context.Context, h Handler) error {
	<-ctx.Done()
	return nil
}
