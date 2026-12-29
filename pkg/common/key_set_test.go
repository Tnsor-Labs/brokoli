package common

import (
	"errors"
	"fmt"
	"testing"
)

func TestKeySet(t *testing.T) {
	set := NewKeySet(0)
	for i := range 2000 {
		if added, err := set.Add(fmt.Sprint(i % 1000)); err != nil || added != (i < 1000) {
			t.Fatalf("key %d: added %v, error %v", i, added, err)
		}
	}

	set = NewKeySet(10 * keySetBytes)
	for i := range 10 {
		if added, err := set.Add(fmt.Sprint(i)); !added || err != nil {
			t.Fatalf("key %d: added %v, error %v", i, added, err)
		}
	}
	if added, err := set.Add("3"); added || err != nil {
		t.Errorf("a key it has, when full: added %v, error %v", added, err)
	}
	var full *TooManyKeysError
	if _, err := set.Add("10"); !errors.As(err, &full) || full.Keys != 10 {
		t.Errorf("a new key, when full: error %v", err)
	}
}
