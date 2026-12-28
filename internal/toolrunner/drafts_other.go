//go:build !unix

package toolrunner

func prepareDraftFile(string) error { return errUnavailable }
