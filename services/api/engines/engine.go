// The Engine interface, its optional capabilities, and the registry of engines. Each
// engine lives in its own file (postgres.go, mysql.go, ...) and registers itself; the
// package documentation is in doc.go.

package engines

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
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
	// ExtraHosts are added to the container's /etc/hosts, e.g. host.docker.internal:host-gateway.
	ExtraHosts []string
}

// Initializer is optionally implemented by engines that need setup once the server is
// ready, such as creating a bucket. Each command runs inside the container, retried
// until it succeeds or the engine's ready timeout passes.
type Initializer interface {
	InitCommands(c Credentials) [][]string
}

// Engine is a database type: what it's called, how to run it, how to tell it's ready,
// and what apps it's attached to are given to reach it. Every engine implements it;
// what only some can do is in the optional interfaces around it.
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

// Setting is one knob of an engine, e.g. a cache's eviction policy.
type Setting struct {
	Key         string   `json:"key"`
	Description string   `json:"description"`
	Default     string   `json:"default"`
	Choices     []string `json:"choices,omitempty"` // if set, the value must be one of these
	Pattern     string   `json:"pattern,omitempty"` // otherwise, a regexp the value must match
}

// Configurable is optionally implemented by engines with settings. Settings reach the
// engine two ways: Configure adjusts the container when it's created, and ApplyCommands
// (run inside it after every start and every change) applies them to a running server.
// Engines whose settings only Configure can apply return nil from ApplyCommands, and
// the platform recreates their container (keeping its data) when settings change.
type Configurable interface {
	Settings() []Setting
	Configure(spec *Container, c Credentials, s map[string]string)
	ApplyCommands(c Credentials, s map[string]string) [][]string
}

// Restarter is optionally implemented by Configurable engines some of whose settings only
// take effect on a restart. PendingRestart is a command run inside the container, after
// ApplyCommands, that prints "t" when a restart is needed.
type Restarter interface {
	PendingRestart(c Credentials) []string
}

// CommandLine is optionally implemented by engines with a command-line client in their
// container, like redis-cli.
type CommandLine interface {
	CLI() string
}

// InPlaceUpgrader is optionally implemented by engines whose newer major versions read
// older versions' data as is, so an upgrade is a restart on the new image.
type InPlaceUpgrader interface {
	UpgradesInPlace() bool
}

// Effective fills in defaults for settings the user hasn't changed.
func Effective(e Engine, overrides map[string]string) map[string]string {
	conf, ok := e.(Configurable)
	if !ok {
		return nil
	}
	s := map[string]string{}
	for _, st := range conf.Settings() {
		s[st.Key] = st.Default
		if v, ok := overrides[st.Key]; ok {
			s[st.Key] = v
		}
	}
	return s
}

// Replicable is optionally implemented by databases that can run read replicas.
type Replicable interface {
	// ReplicationSetup runs once inside the primary so replicas can connect.
	ReplicationSetup(c Credentials) [][]string
	// ReplicaContainer runs a read replica that streams from primaryHost.
	ReplicaContainer(version string, c Credentials, primaryHost string) Container
	// ReplicaReadyCheck exits 0 once a replica is streaming and serving reads.
	ReplicaReadyCheck(c Credentials) []string
	// ReplicaEnv returns the variables for reaching the replicas at host:port.
	ReplicaEnv(c Credentials, host string, port int) map[string]string
}

// Poolable is optionally implemented by engines that can run a connection pooler in
// front of the server (PgBouncer for Postgres), turned on by their "pooling" setting.
type Poolable interface {
	// PoolerContainer runs the pooler for the server reachable at primaryHost:port.
	PoolerContainer(c Credentials, primaryHost string, port int, s map[string]string) Container
	// PoolerEnv returns the variables for reaching the pooler at host:port.
	PoolerEnv(c Credentials, host string, port int) map[string]string
	// PoolerReadyCheck, run inside the server's container, prints 1 once the pooler at
	// poolerHost accepts connections and reaches the server through itself.
	PoolerReadyCheck(c Credentials, poolerHost string) []string
}

// PointInTime is optionally implemented by engines that can be restored to any moment:
// they ship their write-ahead log continuously to an archive in object storage, plus
// periodic base backups. Restores always go to a new database, recovered from a base
// backup and the log up to the moment asked for. An archive's settings (where it is, its
// encryption key, the account that reaches it) are set by the platform, and never put
// in the database's environment: ArchiveSettings hands them to the archiver.
type PointInTime interface {
	// ArchiverImage is the image (and the Dockerfile that builds it) with the archiver.
	ArchiverImage(version string) (image, dockerfile string)
	// Archive configures spec to archive continuously. The server waits for its archive
	// settings (ArchiveSettings) before it starts.
	Archive(spec *Container, c Credentials)
	// ArchiveSettings, run inside the container (as its default user) once it's
	// started, gives the archiver the settings of its archive and, while recovering
	// (Recover), of the source archive (from; nil otherwise), readable by ArchiverUser
	// alone. The settings reach it through its environment.
	ArchiveSettings(archive, from map[string]string) []string
	// BaseBackup, run inside the container as ArchiverUser, takes a base backup.
	BaseBackup() []string
	// ArchiverUser is the container user that BaseBackup and Retain run as.
	ArchiverUser() string
	// Retain, run inside the container as ArchiverUser, deletes all but the newest keep
	// base backups and the log before them.
	Retain(keep int) []string
	// ListBackups, run with the archive's environment, prints the base backups as JSON:
	// [{"backup_name": ..., "finish_time": ...}].
	ListBackups() []string
	// DeleteArchive, run with the archive's environment, deletes the whole archive.
	DeleteArchive() []string
	// SwitchLog, run inside the container, sends the current log segment to the archive.
	SwitchLog(c Credentials) []string
	// ArchiverStatus, run inside the container, prints "archived failed last-archived-time".
	ArchiverStatus(c Credentials) []string
	// Recover configures spec's first start to restore base backup backup from the
	// source archive (whose settings ArchiveSettings gives it), replay the log to
	// target, then promote and archive to its own archive. Later starts are normal starts.
	Recover(spec *Container, backup string, target time.Time)
	// Recovered, run inside the container, exits 0 once recovery finished and the
	// database accepts writes.
	Recovered(c Credentials) []string
	// FinishRecovery, run inside the container, removes the recovery settings.
	FinishRecovery(c Credentials) [][]string
}

// registry holds every registered engine by type. Engines register from init funcs, so
// it's only written before main starts.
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

// SharedRepositories are the repositories (without a tag) of the images the platform
// builds once for every workspace alike: each point-in-time engine's archiver image,
// whose repository doesn't depend on the version.
func SharedRepositories() []string {
	var repos []string
	for _, e := range All() {
		if pit, ok := e.(PointInTime); ok {
			image, _ := pit.ArchiverImage("")
			repo, _, _ := strings.Cut(image, ":")
			repos = append(repos, repo)
		}
	}
	return repos
}

// Types returns every registered type, sorted.
func Types() []string {
	var types []string
	for _, e := range All() {
		types = append(types, e.Type())
	}
	return types
}

// ExecEnv sets an environment variable for a command run inside a container, as an
// element at the start of the command: the runtime takes the leading ones off
// (SplitExecEnvs) and hands them to the command's environment, so secrets reach the
// command without being in any process's arguments.
func ExecEnv(key, value string) string { return execEnvMark + key + "=" + value }

// execEnvMark starts an ExecEnv element. Its NUL byte can't occur in a real argument,
// and its random part, new in every process, can't be guessed, so text from a user (a
// console command, a key's name) can never pass for one.
var execEnvMark = "\x00tarmac-env-" + randomHex(16) + ":"

// randomHex is n random bytes in hex.
func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// SplitExecEnvs separates a command's leading ExecEnv elements, as KEY=value pairs,
// from the command itself. Only leading ones count. Anything after them holding a NUL
// byte, which no real argument can, is an error (ErrMisplacedExecEnv): it's an ExecEnv
// element out of place, or text made to look like one, and passing it on as an
// argument would put its value where any process listing shows it.
func SplitExecEnvs(cmd []string) (env, argv []string, err error) {
	i := 0
	for ; i < len(cmd); i++ {
		k, v, ok := SplitExecEnv(cmd[i])
		if !ok {
			break
		}
		env = append(env, k+"="+v)
	}
	argv = cmd[i:]
	for _, a := range argv {
		if strings.ContainsRune(a, 0) {
			return nil, nil, ErrMisplacedExecEnv
		}
	}
	if len(argv) == 0 {
		argv = nil
	}
	return env, argv, nil
}

// ErrMisplacedExecEnv is SplitExecEnvs' error for a command with an ExecEnv element
// (or any NUL byte) after its first real argument. The command isn't run.
var ErrMisplacedExecEnv = errors.New("a command's environment settings must come before the command")

// SplitExecEnv reads an ExecEnv element.
func SplitExecEnv(arg string) (key, value string, ok bool) {
	rest, ok := strings.CutPrefix(arg, execEnvMark)
	if !ok {
		return "", "", false
	}
	key, value, _ = strings.Cut(rest, "=")
	return key, value, true
}

// Redact is a command as it may be shown: ExecEnv values replaced.
func Redact(cmd []string) []string {
	out := make([]string, len(cmd))
	for i, a := range cmd {
		if k, _, ok := SplitExecEnv(a); ok {
			a = k + "=…"
		}
		out[i] = a
	}
	return out
}

// Password returns a random URL-safe password: 32 hex digits, so it's also safe inside
// SQL and shell quotes.
func Password() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// hostPort joins host and port as host:port.
func hostPort(host string, port int) string {
	return fmt.Sprintf("%s:%d", host, port)
}
