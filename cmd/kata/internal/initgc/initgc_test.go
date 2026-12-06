package initgc

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestShouldManageGC(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{
			name: "unset env allows startup GC management",
			env:  map[string]string{},
			want: true,
		},
		{
			name: "explicit GOGC disables management",
			env:  map[string]string{"GOGC": "50"},
			want: false,
		},
		{
			name: "explicit GOGC off disables management",
			env:  map[string]string{"GOGC": "off"},
			want: false,
		},
		{
			name: "empty GOGC env entry still counts as explicit",
			env:  map[string]string{"GOGC": ""},
			want: false,
		},
		{
			name: "explicit GOMEMLIMIT disables management",
			env:  map[string]string{"GOMEMLIMIT": "256MiB"},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := shouldManageGC(func(key string) (string, bool) {
				v, ok := tc.env[key]
				return v, ok
			})
			assert.Equal(t, tc.want, got)
		})
	}
}
