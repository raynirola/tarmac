// Package engines defines the database types neocloud can provision.
//
// To add a database type, add one file that implements Engine and calls Register
// in an init func. Provisioning, private networking, attaching to apps, env
// injection, the API, CLI and dashboard all work through this interface, so
// nothing else changes.
package engines

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
)

// Credentials are whatever an engine needs to connect: user, password, database name...
// They're generated once by NewCredentials and stored with the database.
type Credentials map[string]string

// Container describes how to run one database instance.
type Container struct {
	Image   string
	Port    int               // port the database listens on inside the container
	DataDir string            // directory persisted on the database's volume
	Env     map[string]string // container environment
	Args    []string          // arguments after the image name, if any

	// Entrypoint, if set, replaces the image's; e.g. /bin/sh -c to write a config file first.
	Entrypoint string
}

// Initializer is optionally implemented by engines that need setup once the server is
// ready, such as creating a bucket. Each command runs inside the container, retried
// until it succeeds or the engine's ready timeout passes.
type Initializer interface {
	InitCommands(c Credentials) [][]string
}

type Engine interface {
	// Type is the stable identifier used in the API and CLI, e.g. "postgres".
	Type() string
	// Category is the kind of service it provides: "database", "cache", "queue" or "storage".
	Category() string
	// Name is the human-readable name, e.g. "PostgreSQL".
	Name() string
	// Versions lists the supported versions, default first.
	Versions() []string
	// NewCredentials generates credentials for a new database called dbName.
	NewCredentials(dbName string) Credentials
	// Container describes the container that runs the database.
	Container(version string, c Credentials) Container
	// ReadyCheck is a command run inside the container that exits 0 once
	// the database accepts connections.
	ReadyCheck(c Credentials) []string
	// URL is the connection URL for a database reachable at host:port.
	URL(c Credentials, host string, port int) string
	// AppEnv returns the variables injected into apps the database is attached to.
	AppEnv(c Credentials, host string, port int) map[string]string
}

// BuildHinter is optionally implemented by engines whose clients need something
// at build time, such as a PHP extension. Hints are Railpack variables; list-valued
// ones from several attached databases are merged (see MergeBuildHints).
type BuildHinter interface {
	BuildHints() map[string]string
}

// listHints are the build hints whose values are comma-separated lists.
var listHints = map[string]bool{"RAILPACK_PHP_EXTENSIONS": true}

// MergeBuildHints combines hints from several engines, joining list values.
func MergeBuildHints(all ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, hints := range all {
		for k, v := range hints {
			if prev, ok := merged[k]; ok && listHints[k] {
				v = prev + "," + v
			}
			merged[k] = v
		}
	}
	return merged
}

// Backuper is optionally implemented by engines whose data can be backed up. Both
// commands run inside the container: one writes a backup to stdout, the other reads one
// from stdin and replaces the data with it.
type Backuper interface {
	BackupCommand(c Credentials) []string
	RestoreCommand(c Credentials) []string
	BackupExtension() string // file extension for the backup format, e.g. "pgdump"
}

var registry = map[string]Engine{}

// Register makes an engine available. Call it from an init func.
func Register(e Engine) {
	if _, dup := registry[e.Type()]; dup {
		panic("engines: duplicate type " + e.Type())
	}
	registry[e.Type()] = e
}

// Get returns the engine for a type.
func Get(typ string) (Engine, bool) {
	e, ok := registry[typ]
	return e, ok
}

// All returns every registered engine, sorted by type.
func All() []Engine {
	all := make([]Engine, 0, len(registry))
	for _, e := range registry {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Type() < all[j].Type() })
	return all
}

// Types returns every registered type, sorted.
func Types() []string {
	var types []string
	for _, e := range All() {
		types = append(types, e.Type())
	}
	return types
}

// Password returns a random URL-safe password.
func Password() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hostPort(host string, port int) string {
	return fmt.Sprintf("%s:%d", host, port)
}
