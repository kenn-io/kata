package httpd_test

import (
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
)

func init() { httpd.NewServer = daemon.NewServer }
