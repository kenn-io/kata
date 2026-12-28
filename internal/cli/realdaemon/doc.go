// Package realdaemon runs kata commands against a real daemon, database, port or
// program.
//
// Only end-to-end tests need it. Test the flags, requests and output of a command
// with clitest.FakeDaemon. Test a rule that the daemon or the database decides in
// the package that decides it.
package realdaemon
