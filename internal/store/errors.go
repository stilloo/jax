package store

import "errors"

type Rejected struct{ Reason string }

func (e Rejected) Error() string { return "rejected:" + e.Reason }
func (Rejected) exitCode() int   { return 3 }

type NotFound struct{ What string }

func (e NotFound) Error() string { return "not found: " + e.What }
func (NotFound) exitCode() int   { return 4 }

type Busy struct{}

func (Busy) Error() string { return "store busy, retry" }

type Retry struct{}

func (Retry) Error() string { return "retry" }

type codedError interface {
	error
	exitCode() int
}

func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var coded codedError
	if errors.As(err, &coded) {
		return coded.exitCode()
	}
	return 1
}
func databaseError(err error) error {
	var code interface{ Code() int }
	if errors.As(err, &code) && code.Code()&255 == 5 {
		return Busy{}
	}
	return err
}
