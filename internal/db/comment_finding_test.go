package db

import "testing"

func TestValidateCommentFinding(t *testing.T) {
	const target = "01AAAAAAAAAAAAAAAAAAAAAAAA"
	tests := []struct {
		name     string
		replyTo  string
		severity string
		scope    string
		key      string
		wantErr  bool
	}{
		{name: "plain comment"},
		{name: "section containing a colon", severity: "nit", scope: "Upgrade: rollback"},
		{name: "invalid severity", severity: "critical", wantErr: true},
		{name: "scope without severity", scope: "a.go:1", wantErr: true},
		{name: "key without severity", key: "k", wantErr: true},
		{name: "scope is opaque text", severity: "major", scope: "a.go:20-10"},
		{name: "untrimmed scope", severity: "major", scope: " a.go", wantErr: true},
		{name: "scope with newline", severity: "major", scope: "a.go\nb.go", wantErr: true},
		{name: "key with space", severity: "major", key: "round 1", wantErr: true},
		{name: "finding as reply", replyTo: target, severity: "major", wantErr: true},
		{name: "plain reply", replyTo: target},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCommentFinding(tt.replyTo, CommentFinding{FindingSeverity: tt.severity, FindingScope: tt.scope, FindingKey: tt.key})
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateCommentFinding() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}
