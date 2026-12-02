package demo

import "testing"

func TestNewStore(t *testing.T) {
	s := NewStore(nil)
	if s == nil || s.cache == nil {
		t.Fatal("NewStore must initialise the cache")
	}
}
