// Package httpd holds what every daemon route shares: server configuration,
// authentication, project and issue authorization, middleware, and event
// publishing. It serves the routes its caller registers and knows none itself.
package httpd
