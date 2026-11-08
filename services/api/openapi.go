// The public API's OpenAPI 3.1 description, served at GET /v1/openapi.json and kept in
// docs/openapi.json. Paths come from the router itself, so every endpoint is listed and
// none goes stale; the core resources' request and response bodies are described from
// their Go types. Generate SDKs from it (openapi-generator, oapi-codegen, openapi-ts...).
// `go test ./services/api -run TestOpenAPIFile -update` rewrites docs/openapi.json; CI
// fails if it's out of date.

package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

// apiDocs describe the main operations. Others are listed with their path alone.
var apiDocs = map[string]apiDoc{
	"GET /healthz":                  {Summary: "Platform health", Response: map[string]string{}},
	"GET /v1/openapi.json":          {Summary: "This document", Response: map[string]any{}},
	"GET /v1/projects":              {Summary: "List projects", Response: []Project{}},
	"POST /v1/projects":             {Summary: "Create a project", Request: struct{ Name, Env string }{}, Response: Project{}},
	"GET /v1/projects/{project}":    {Summary: "Get a project with its environments and services", Response: Project{}},
	"PATCH /v1/projects/{project}":  {Summary: "Rename a project", Request: struct{ Name string }{}, Response: Project{}},
	"DELETE /v1/projects/{project}": {Summary: "Delete a project and everything in it"},
	envDoc("POST", ""):              {Summary: "Create or clone an environment", Request: createEnvRequest{}, Response: Environment{}},
	envDoc("GET", "/{env}"):         {Summary: "Get an environment", Response: Environment{}},
	envDoc("PATCH", "/{env}"):       {Summary: "Rename, protect, set the lifetime of, or make default an environment", Request: updateEnvRequest{}, Response: Environment{}},
	envDoc("DELETE", "/{env}"):      {Summary: "Delete an environment"},
	svcDoc("POST", ""):              {Summary: "Create a service: an app, worker, scheduled job, or (with engine) a database, cache, queue or bucket", Request: createServiceRequest{}, Response: Service{}},
	svcDoc("GET", "/{service}"):     {Summary: "Get a service", Response: Service{}},
	svcDoc("PATCH", "/{service}"):   {Summary: "Change a service's settings", Request: serviceSettings{}, Response: Service{}},
	svcDoc("DELETE", "/{service}"):  {Summary: "Delete a service"},
	svcDoc("POST", "/{service}/deployments"): {Summary: "Deploy source: the body is a .tar.gz of the app's folder", Response: Deployment{},
		Query: []string{"create", "type"}, RequestType: "application/gzip"},
	svcDoc("GET", "/{service}/deployments"):   {Summary: "List a service's deployments", Response: []Deployment{}},
	svcDoc("POST", "/{service}/deploy-image"): {Summary: "Deploy a prebuilt image from a registry", Request: struct{ Image string }{}, Response: Deployment{}, Query: []string{"create", "type"}},
	svcDoc("POST", "/{service}/redeploy"):     {Summary: "Run the live image again with the current configuration", Response: Deployment{}},
	svcDoc("POST", "/{service}/rebuild"):      {Summary: "Build the live deployment's source again", Response: Deployment{}},
	svcDoc("POST", "/{service}/scale"):        {Summary: "Set the replica count, in place", Request: struct{ Replicas int }{}, Response: Service{}},
	svcDoc("GET", "/{service}/variables"):     {Summary: "List the variables a service gets, with where each comes from", Response: []EnvVar{}},
	svcDoc("PATCH", "/{service}/variables"):   {Summary: "Set and unset a service's variables; live services it affects redeploy", Request: variablesRequest{}},
	svcDoc("GET", "/{service}/backups"):       {Summary: "List a database's backups", Response: []Backup{}},
	svcDoc("POST", "/{service}/backups"):      {Summary: "Back up a database now", Response: Backup{}},
	svcDoc("GET", "/{service}/metrics"):       {Summary: "CPU, memory, requests, p95 latency and 5xx per step", Response: []MetricPoint{}, Query: []string{"minutes"}},
	svcDoc("GET", "/{service}/requests"):      {Summary: "Recent requests through the edge", Response: []RequestLog{}, Query: []string{"limit", "deployment"}},
	"GET /v1/deployments/{id}":                {Summary: "Get a deployment", Response: Deployment{}},
	svcDoc("GET", "/{service}/operations"):    {Summary: "List a database's deployments: each start, restart, settings change, upgrade, restore or failover", Response: []ServiceOp{}},
	"GET /v1/operations/{id}":                 {Summary: "Get one of a database's deployments", Response: ServiceOp{}},
	"POST /v1/deployments/{id}/cancel":        {Summary: "Cancel a deployment in progress"},
	"POST /v1/deployments/{id}/rollback":      {Summary: "Roll back to a deployment's image and configuration", Response: Deployment{}},
	"POST /v1/deployments/{id}/approve":       {Summary: "Approve a deployment waiting in a protected environment", Response: Deployment{}},
	"GET /v1/me":                              {Summary: "The signed-in account", Response: User{}},
	"POST /v1/me/verify":                      {Summary: "Email a new link to confirm the account's address", Response: map[string]string{}},
	"POST /v1/auth/verify": {Summary: "Confirm an account's email with its link's token; without that account's token or the challenge of its sign-in, also set a new password, which signs it out everywhere",
		Request: verifyRequest{}, Response: User{}},
	"POST /v1/auth/password/reset": {Summary: "Set a new password with a reset link's token, which signs the account out everywhere", Request: struct{ Token, Password string }{}, Response: resetResult{}},
	"POST /v1/auth/login": {Summary: "Check an email and password; answers with a challenge for the second factor, or a 403 enrollment_required with a challenge to enroll one",
		Request: struct{ Email, Password string }{}, Response: signInChallenge{}},
	"POST /v1/auth/login/second-factor": {Summary: "Finish signing in with the challenge and an authenticator or recovery code; answers with an API token",
		Request: secondFactorRequest{}, Response: map[string]any{}},
	"POST /v1/auth/login/enroll/email": {Summary: "Prove an account with no second factor has its address, with its sign-in challenge and the code emailed there; enrolling takes it",
		Request: emailCodeRequest{}, Response: map[string]string{}},
	"POST /v1/auth/login/enroll/email/send": {Summary: "Email another code for the sign-in challenge of an account with no second factor (or a confirmation link, if its address isn't confirmed)",
		Request: struct{ Challenge string }{}, Response: map[string]string{}},
	"POST /v1/auth/login/enroll": {Summary: "Start setting up an authenticator app for an account with no second factor, with its sign-in challenge, once it proved its address",
		Request: struct{ Challenge, Name string }{}, Response: totpSetup{}},
	"POST /v1/auth/login/enroll/confirm": {Summary: "Confirm the authenticator app with a code and finish signing in; answers with an API token and recovery codes, shown once",
		Request: confirmEnrollRequest{}, Response: map[string]any{}},
	"POST /v1/auth/cli":            {Summary: "Start signing the CLI in from the browser: a code to approve at the dashboard, and a handle to poll with", Response: map[string]any{}},
	"POST /v1/auth/cli/poll":       {Summary: "Poll a browser sign-in: 202 while it waits, then an API token, once", Request: cliPollRequest{}, Response: map[string]any{}},
	"POST /v1/operator/reset-2fa":  {Summary: "Remove every second factor and recovery code of an account, for operators who signed in recently; its owner is emailed, and enrolls again at the next sign-in", Request: struct{ Email string }{}, Response: map[string]string{}},
	"GET /v1/workspaces":           {Summary: "Workspaces you belong to", Response: []Workspace{}},
	"GET /v1/tokens":               {Summary: "Your API tokens that haven't expired", Response: []APIToken{}},
	"POST /v1/tokens":              {Summary: "Make an API token (full or read-only, expiring); a token can't make one broader or longer-lived than itself", Request: createTokenRequest{}, Response: createdToken{}},
	"GET /v1/suspended-workspaces": {Summary: "Suspended workspaces, for operators", Response: []SuspendedWorkspace{}},
	"POST /v1/suspended-workspaces/{workspace}/restore": {Summary: "Restore a suspended workspace to an owner, for operators; its services start again",
		Request: restoreRequest{}, Response: SuspendedWorkspace{}},
	"DELETE /v1/suspended-workspaces/{workspace}": {Summary: "Delete a suspended workspace and everything in it, for operators"},

	svcDoc("POST", "/{service}/domains"): {Summary: "Add a custom domain; it's served once its TXT record is verified",
		Request: struct{ Hostname string }{}, Response: CustomDomain{}},
	svcDoc("POST", "/{service}/domains/{hostname}/verify"): {Summary: "Check a pending domain's TXT record and start serving it", Response: CustomDomain{}},

	// Logs come a page at a time: from offset, or the last tail bytes. X-Next-Offset is
	// where the next page starts, and X-More-Log says there's more already.
	"GET /v1/deployments/{id}/logs":         {Summary: "A page of a deployment's build and deploy log, as plain text", Query: []string{"offset", "tail"}},
	"GET /v1/runs/{id}/logs":                {Summary: "A page of a job run's log, as plain text", Query: []string{"offset", "tail"}},
	"GET /v1/operations/{id}/logs":          {Summary: "A page of a database deployment's log, as plain text", Query: []string{"offset", "tail"}},
	svcDoc("GET", "/{service}/logs/search"): {Summary: "Search a service's output, newest first; X-Next-Before is the next page's before", Response: []LogEntry{}, Query: logSearchQuery},
	envDoc("GET", "/{env}/logs/search"):     {Summary: "Search every service's output in an environment, newest first; X-Next-Before is the next page's before", Response: []LogEntry{}, Query: logSearchQuery},
}

// logSearchQuery are the log searches' query parameters.
var logSearchQuery = []string{"q", "since", "stream", "deployment", "before", "limit"}

// apiDoc describes one operation: its summary, bodies and query parameters.
type apiDoc struct {
	Summary     string
	Request     any      // body type, described from its fields
	RequestType string   // content type when it isn't JSON
	Response    any      // 2xx body type
	Query       []string // query parameters
}

// Path prefixes of the environments and services collections, for apiDocs' keys.
const (
	envBase = "/v1/projects/{project}/environments"
	svcBase = envBase + "/{env}/services"
)

// envDoc is the apiDocs key of an environments route: method, then envBase + rest.
func envDoc(method, rest string) string { return method + " " + envBase + rest }

// svcDoc is the apiDocs key of a services route: method, then svcBase + rest.
func svcDoc(method, rest string) string { return method + " " + svcBase + rest }

// createEnvRequest is the body of POST .../environments (handleCreateEnvironment).
type createEnvRequest struct {
	Name    string `json:"name"`
	From    string `json:"from,omitempty"`    // clone this environment
	Data    bool   `json:"data,omitempty"`    // with from: copy its databases' data
	TTL     string `json:"ttl,omitempty"`     // a preview, deleted after e.g. 48h
	Cluster string `json:"cluster,omitempty"` // the nodes it runs on; platform operators only
	Default bool   `json:"default,omitempty"`
}

// updateEnvRequest is the body of PATCH .../environments/{env} (handleUpdateEnvironment).
type updateEnvRequest struct {
	Name      *string `json:"name,omitempty"`
	Default   *bool   `json:"default,omitempty"`
	Protected *bool   `json:"protected,omitempty"`
	TTL       *string `json:"ttl,omitempty"`
}

// createServiceRequest describes the body of POST .../services, an anonymous struct in
// handleCreateService.
type createServiceRequest struct {
	Name            string `json:"name"`
	Type            string `json:"type,omitempty"`   // app, worker or cron
	Engine          string `json:"engine,omitempty"` // postgres, mysql, mongodb, redis, valkey, rabbitmq, seaweedfs
	Version         string `json:"version,omitempty"`
	StartCommand    string `json:"start_command,omitempty"`
	PreDeploy       string `json:"pre_deploy,omitempty"`
	Schedule        string `json:"schedule,omitempty"`
	HealthcheckPath string `json:"healthcheck_path,omitempty"`
	// Engines only: a starting size, and which variables to add to the environment as
	// references (${{name.KEY}}); all when left out, none when empty.
	CPULimit        float64  `json:"cpu_limit,omitempty"`
	MemoryLimitMB   int      `json:"memory_limit_mb,omitempty"`
	BackupRetention int      `json:"backup_retention,omitempty"`
	EnvVariables    []string `json:"env_variables,omitempty"`
}

// variablesRequest is the body of PATCH .../variables (handleUpdateVariables).
type variablesRequest struct {
	Set       map[string]string `json:"set,omitempty"`
	Secret    []string          `json:"secret,omitempty"`     // keys in Set to keep hidden once saved
	NotSecret []string          `json:"not_secret,omitempty"` // keys in Set that were secret and can be read back from now on; others already secret stay so
	Unset     []string          `json:"unset,omitempty"`
}

// pathParam matches a path's {parameters}.
var pathParam = regexp.MustCompile(`\{([a-z_]+)\}`)

// openAPISpec builds the document from the registered routes. Only API routes (under
// /v1/, and /healthz) are in it.
func openAPISpec(patterns []string) map[string]any {
	schemas := map[string]any{}
	paths := map[string]map[string]any{}
	for _, p := range patterns {
		method, path, _ := strings.Cut(p, " ")
		if !strings.HasPrefix(path, "/v1/") && path != "/healthz" {
			continue // the dashboard, webhooks and assets
		}
		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		paths[path][strings.ToLower(method)] = openAPIOperation(p, method, path, schemas)
	}
	schemas["Error"] = map[string]any{"type": "object", "properties": map[string]any{"error": map[string]string{"type": "string"}}}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{"title": "tarmac API", "version": "1",
			"description": "Deploy apps, databases and environments. Authenticate with an API token (`tarmac tokens create <name>`) as a Bearer token; act in a workspace other than your first with the X-Tarmac-Workspace header."},
		"servers":    []any{map[string]string{"url": "/"}},
		"security":   []any{map[string]any{"token": []string{}}},
		"paths":      paths,
		"components": map[string]any{"schemas": schemas, "securitySchemes": map[string]any{"token": map[string]string{"type": "http", "scheme": "bearer"}}},
	}
}

// openAPIOperation describes the route pattern p (method and path) from apiDocs,
// adding the schemas of its bodies to schemas.
func openAPIOperation(p, method, path string, schemas map[string]any) map[string]any {
	doc := apiDocs[p]
	op := map[string]any{"operationId": operationID(method, path), "tags": []string{tagOf(path)}}
	if doc.Summary != "" {
		op["summary"] = doc.Summary
	}
	if a, ok := auditActions[p]; ok {
		op["x-tarmac-audit-action"] = a
	}
	var params []any
	for _, m := range pathParam.FindAllStringSubmatch(path, -1) {
		params = append(params, map[string]any{"name": m[1], "in": "path", "required": true, "schema": map[string]string{"type": "string"}})
	}
	for _, q := range doc.Query {
		params = append(params, map[string]any{"name": q, "in": "query", "schema": map[string]string{"type": "string"}})
	}
	if len(params) > 0 {
		op["parameters"] = params
	}
	switch {
	case doc.RequestType != "":
		op["requestBody"] = map[string]any{"required": true, "content": map[string]any{doc.RequestType: map[string]any{"schema": map[string]string{"type": "string", "format": "binary"}}}}
	case doc.Request != nil:
		op["requestBody"] = map[string]any{"required": true, "content": jsonContent(schemaOf(reflect.TypeOf(doc.Request), schemas))}
	}
	ok := map[string]any{"description": "OK"}
	if doc.Response != nil {
		ok["content"] = jsonContent(schemaOf(reflect.TypeOf(doc.Response), schemas))
	}
	code := "200"
	if method == http.MethodPost && doc.Response != nil {
		code = "201"
	}
	if method == http.MethodDelete {
		code, ok = "204", map[string]any{"description": "Deleted"}
	}
	op["responses"] = map[string]any{code: ok, "default": map[string]any{"description": "An error", "content": jsonContent(map[string]string{"$ref": "#/components/schemas/Error"})}}
	if publicRoutes[p] {
		op["security"] = []any{}
	}
	return op
}

// jsonContent is an OpenAPI content map of one JSON schema.
func jsonContent(schema any) map[string]any {
	return map[string]any{"application/json": map[string]any{"schema": schema}}
}

// operationID is e.g. "post_services_deploy_image" for POST .../services/{service}/deploy-image:
// the method and the path's literal segments after /v1.
func operationID(method, path string) string {
	var parts []string
	for _, seg := range strings.Split(strings.TrimPrefix(path, "/v1"), "/") {
		if seg != "" && !strings.HasPrefix(seg, "{") {
			parts = append(parts, strings.NewReplacer("-", "_", ".", "_").Replace(seg))
		}
	}
	// Disambiguate collections from items: GET /projects vs GET /projects/{project}.
	if strings.HasSuffix(path, "}") {
		parts = append(parts, "item")
	}
	return strings.ToLower(method) + "_" + strings.Join(parts, "_")
}

// tagOf groups an operation by the last resource in its path.
func tagOf(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i := len(segs) - 1; i >= 0; i-- {
		if s := segs[i]; s != "v1" && !strings.HasPrefix(s, "{") && !strings.Contains(s, ".") {
			if i > 1 && slices.Contains([]string{"variables", "links", "backups", "volumes", "domains", "verify", "alerts", "logs", "search", "restore", "cancel", "approve", "rollback", "scale", "redeploy", "rebuild", "restart", "deploy-image", "pitr", "metrics", "requests", "runs", "operations"}, s) {
				continue // an action or sub-resource: tag by what it's on
			}
			return s
		}
	}
	return "platform"
}

// timeType is time.Time, described as a date-time string.
var timeType = reflect.TypeOf(time.Time{})

// schemaOf describes a Go type, adding named structs to schemas and referring to them.
func schemaOf(t reflect.Type, schemas map[string]any) any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType:
		return map[string]string{"type": "string", "format": "date-time"}
	case t.Kind() == reflect.String:
		return map[string]string{"type": "string"}
	case t.Kind() == reflect.Bool:
		return map[string]string{"type": "boolean"}
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		return map[string]string{"type": "integer"}
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		return map[string]string{"type": "number"}
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]string{"type": "string"}
		}
		return map[string]any{"type": "array", "items": schemaOf(t.Elem(), schemas)}
	case t.Kind() == reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": schemaOf(t.Elem(), schemas)}
	case t.Kind() == reflect.Interface:
		return map[string]any{}
	case t.Kind() != reflect.Struct:
		return map[string]any{}
	}
	if name := t.Name(); name != "" {
		name = strings.ToUpper(name[:1]) + name[1:] // serviceSettings → ServiceSettings, for SDKs
		if _, ok := schemas[name]; !ok {
			schemas[name] = nil // placeholder: types that refer to themselves
			schemas[name] = structSchema(t, schemas)
		}
		return map[string]string{"$ref": "#/components/schemas/" + name}
	}
	return structSchema(t, schemas)
}

// structSchema describes a struct's exported fields, by their JSON names; embedded
// structs without a JSON name contribute their fields.
func structSchema(t reflect.Type, schemas map[string]any) map[string]any {
	props := map[string]any{}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name) // encoding/json matches field names case-insensitively
		}
		if f.Anonymous && f.Tag.Get("json") == "" && f.Type.Kind() == reflect.Struct {
			for k, v := range structSchema(f.Type, schemas)["properties"].(map[string]any) {
				props[k] = v
			}
			continue
		}
		props[name] = schemaOf(f.Type, schemas)
	}
	return map[string]any{"type": "object", "properties": props}
}

// handleOpenAPI serves the document for the registered routes, indented.
func (s *server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(openAPISpec(s.apiPatterns))
}
