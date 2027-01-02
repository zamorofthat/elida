//go:build !unix

package runnerapi

import "errors"

func checkDirectory(string) error { return errors.New("agent registration requires a Unix host") }
