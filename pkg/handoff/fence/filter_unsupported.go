//go:build !linux || (!amd64 && !arm64)

package fence

import (
	"errors"
	"time"
)

var errUnsupported = errors.New("gateway fencing requires Linux on amd64 or arm64")

type Filter struct{}

func New(string, int) (*Filter, error)   { return nil, errUnsupported }
func NewService(string) (*Filter, error) { return nil, errUnsupported }
func Now() (time.Duration, error)        { return 0, errUnsupported }
func (*Filter) Set(time.Duration) error  { return errUnsupported }
func (*Filter) Close() error             { return nil }
func (*Filter) Interface() string        { return "" }
func (*Filter) BindService() error       { return errUnsupported }
