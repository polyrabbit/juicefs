package utils

import (
	"errors"
	"strings"
)

func RootError(err error) error {
	for {
		unwrappedErr := errors.Unwrap(err)
		if unwrappedErr == nil {
			return err
		}
		err = unwrappedErr
	}
}

func ErrLabel(err error) string {
	if err == nil {
		return ""
	}
	err = RootError(err)
	// strip request id and host id in string: NoSuchKey: The specified key does not exist. status code: 404, request id: cp5mu12dcjhje0i5rprg, host id:
	errStr := err.Error()
	idx := strings.Index(errStr, ",")
	if idx != -1 {
		errStr = errStr[:idx]
	}
	return strings.TrimSpace(errStr)
}
