package mcpprogress

import (
	"reflect"
	"testing"
)

func TestSplit(t *testing.T) {
	p := Update{Progress: 1.5}
	for _, tc := range []struct {
		meta, want map[string]any
		found      bool
	}{
		{nil, nil, false},
		{map[string]any{Name: "other"}, map[string]any{Name: "other"}, false},
		{map[string]any{Name: p}, nil, true},
		{map[string]any{Name: p, "audit": 42}, map[string]any{"audit": 42}, true},
	} {
		got, u, ok := Split(tc.meta)
		if !reflect.DeepEqual(got, tc.want) || ok != tc.found || (ok && (u != p || tc.meta[Name] != p)) {
			t.Errorf("Split(%v) = %v, %+v, %v", tc.meta, got, u, ok)
		}
	}
}
