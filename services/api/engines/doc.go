// Package engines defines the database types tarmac can provision.
//
// To add a database type, add one file that implements Engine and calls Register
// in an init func. Provisioning, private networking, attaching to apps, env
// injection, the API, CLI and dashboard all work through this interface, so
// nothing else changes. What only some engines can do (backups, settings, read
// replicas, connection pooling, point-in-time restore...) is an optional
// interface next to Engine, which the platform checks for with a type assertion.
package engines
