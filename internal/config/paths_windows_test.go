//go:build windows

package config_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/testfix"
)

func TestDBHashParentAfterJunction(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "junction")
	testfix.MkJunction(t, link, t.TempDir())
	assert.Equal(t, config.DBHash(filepath.Join(dir, "kata.db")), config.DBHash(link+`\..\kata.db`))
}
