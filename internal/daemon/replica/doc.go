// Package replica joins a local project to a federation hub, moves it to a new
// hub address, and takes it out again. It owns the local credentials and leave
// state; the HTTP routes that use it are in other packages.
package replica
