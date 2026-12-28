//go:build !linux

package signal

import "errors"

func Local(string, string) (bool, error) {
	return false, errors.New("public route observation requires Linux")
}
