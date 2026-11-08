// App accounts: apps, and the people connecting to a database, use an account of its own
// that can do what an app does with its own data and nothing more (not a superuser or
// root, no other databases, no server administration). The engine's admin account, in
// the credentials' "user" and "password", is the platform's own, for maintenance, and is
// never handed out.

package engines

// The credentials' keys for the app account.
const (
	AppUserKey     = "app_user"
	AppPasswordKey = "app_password"
)

// AppAccounts is implemented by engines whose apps get an account of their own, apart
// from the admin one. Their NewCredentials include it.
type AppAccounts interface {
	// AppUser is the app account's name.
	AppUser() string
	// AppAccountCommands, run inside the container after every start, create the app
	// account or bring it in line with c: its password and rights. They can be run any
	// number of times.
	AppAccountCommands(c Credentials) [][]string
}

// AppUser is the app account's user.
func (c Credentials) AppUser() string { return c[AppUserKey] }

// AppPassword is the app account's password.
func (c Credentials) AppPassword() string { return c[AppPasswordKey] }

// UserKey is the key of the user apps connect as in credentials of engine e: the app
// account's, or, for an engine whose one account is already limited to the app's own
// data (MySQL's), "user".
func UserKey(e Engine) string {
	if _, ok := e.(AppAccounts); ok {
		return AppUserKey
	}
	return "user"
}

// PasswordKey is the key of the password apps use in credentials of engine e: the app
// account's, or, for an engine whose one account is already limited to the app's own
// data (MySQL's), "password".
func PasswordKey(e Engine) string {
	if _, ok := e.(AppAccounts); ok {
		return AppPasswordKey
	}
	return "password"
}
