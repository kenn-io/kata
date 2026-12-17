package db

import "testing"

func TestValidateCommentFinding(t *testing.T) {
	const target = "01AAAAAAAAAAAAAAAAAAAAAAAA"
	tests := []struct {
		name        string
		replyTo     string
		replyKind   string
		severity    string
		scope       string
		key         string
		disposition string
		wantErr     bool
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
		{name: "finding as reply", replyTo: target, replyKind: "reply", severity: "major", wantErr: true},
		{name: "accepted risk reply", replyTo: target, replyKind: "reply", disposition: "accepted_risk"},
		{name: "accepted risk on root", disposition: "accepted_risk", wantErr: true},
		{name: "accepted risk on confirm", replyTo: target, replyKind: "confirm", disposition: "accepted_risk", wantErr: true},
		{name: "unknown disposition", replyTo: target, replyKind: "reply", disposition: "declined", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCommentFinding(tt.replyTo, tt.replyKind, CommentFinding{FindingSeverity: tt.severity, FindingScope: tt.scope, FindingKey: tt.key, FindingDisposition: tt.disposition})
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateCommentFinding() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}
