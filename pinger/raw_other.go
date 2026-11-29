//go:build !linux

package pinger

import "context"

type rawLink struct{}

func (s *Sender) runRaw(context.Context, *limiter) bool {
	return false
}
