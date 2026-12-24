// Package endtoend runs kata commands against a real daemon and database.
//
// Keep about one test for each command, for its plain success path. Add another
// only when the command and the daemon must agree on something that canned
// responses cannot prove. Test flags, requests and output in the package of the
// command, and rules in the daemon or database package that decides them.
package endtoend
