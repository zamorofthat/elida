//go:build !kv_events

package proxy

import "errors"

func (k *kvRouter) startEvents() error {
	return errors.New("KV event routing requires a build with -tags kv_events")
}
