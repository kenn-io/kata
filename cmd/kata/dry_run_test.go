package main

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestResolveDryRunFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    bool
		wantErr bool
	}{
		{name: "canonical", args: []string{"--dry-run"}, want: true},
		{name: "legacy", args: []string{"--dry"}, want: true},
		{name: "equal true", args: []string{"--dry-run=true", "--dry=true"}, want: true},
		{name: "equal false", args: []string{"--dry-run=false", "--dry=false"}},
		{name: "conflict", args: []string{"--dry-run=false", "--dry=true"}, wantErr: true},
		{name: "conflict reverse", args: []string{"--dry=true", "--dry-run=false"}, wantErr: true},
		{name: "repeated same true", args: []string{"--dry-run", "--dry-run=true"}, want: true},
		{name: "repeated same false", args: []string{"--dry-run=false", "--dry-run=false"}},
		{name: "repeated mixed", args: []string{"--dry-run=false", "--dry-run=true"}, wantErr: true},
		{name: "repeated mixed reverse", args: []string{"--dry-run=true", "--dry-run=false"}, wantErr: true},
		{name: "legacy mixed", args: []string{"--dry", "--dry=false"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			var got bool
			registerDryRunFlags(cmd, &got, "")
			err := cmd.ParseFlags(tc.args)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
