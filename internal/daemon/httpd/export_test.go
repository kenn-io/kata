package httpd

// NewServer builds a server with every daemon route. This package cannot import
// the daemon package that owns those routes, so routes_test.go supplies it.
var NewServer func(Config) *Server
