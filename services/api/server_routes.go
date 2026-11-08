// The route table: every API and dashboard route, by area, registered through the
// router (audit.go), which adds authentication and auditing. openapi.go describes the
// API routes; the dashboard's are registered by dashboardRoutes (dashboard.go).

package main

// Path prefixes of a project, one of its environments, and one of that environment's
// services.
const (
	projectRoute = "/v1/projects/{project}"
	envRoute     = projectRoute + "/environments/{env}"
	serviceRoute = envRoute + "/services/{service}"
)

// registerRoutes adds every API and dashboard route (openapi.go lists them).
func (s *server) registerRoutes(rt *router) {
	rt.HandleFunc("GET /healthz", s.handleHealthz)
	rt.HandleFunc("GET /v1/engines", s.handleEngines)
	rt.HandleFunc("GET /v1/ca", s.handleCA)

	s.apiProjectRoutes(rt)
	s.apiServiceRoutes(rt)
	s.apiServiceOpsRoutes(rt)
	s.apiDeploymentRoutes(rt)
	s.apiAccountRoutes(rt)
	s.apiGitHubRoutes(rt)
	rt.HandleFunc("GET /v1/nodes", s.handleNodes)
	rt.HandleFunc("GET /v1/suspended-workspaces", s.handleSuspendedWorkspaces)
	rt.HandleFunc("POST /v1/suspended-workspaces/{workspace}/restore", s.handleRestoreWorkspace)
	rt.HandleFunc("DELETE /v1/suspended-workspaces/{workspace}", s.handleDeleteSuspendedWorkspace)
	rt.HandleFunc("GET /v1/stream", s.handleStream)
	rt.HandleFunc("GET /assets/live.js", handleLiveJS)
	rt.HandleFunc("GET /v1/audit", s.handleAudit)
	rt.HandleFunc("GET /v1/usage", s.handleUsage)

	s.dashboardRoutes(rt)
	rt.HandleFunc("GET /v1/openapi.json", s.handleOpenAPI)
}

// apiProjectRoutes adds the routes of projects and environments, and their variables.
func (s *server) apiProjectRoutes(rt *router) {
	rt.HandleFunc("GET /v1/projects", s.handleListProjects)
	rt.HandleFunc("POST /v1/projects", s.handleCreateProject)
	rt.HandleFunc("PATCH /v1/projects/{project}", s.handleUpdateProject)
	rt.HandleFunc("GET "+projectRoute, s.handleGetProject)
	rt.HandleFunc("DELETE "+projectRoute, s.handleDeleteProject)
	rt.HandleFunc("GET "+projectRoute+"/variables", s.handleGetVariables(scopeProject))
	rt.HandleFunc("PATCH "+projectRoute+"/variables", s.handleUpdateVariables(scopeProject))

	rt.HandleFunc("POST "+projectRoute+"/environments", s.handleCreateEnvironment)
	rt.HandleFunc("GET "+envRoute, s.handleGetEnvironment)
	rt.HandleFunc("PATCH "+envRoute, s.handleUpdateEnvironment)
	rt.HandleFunc("DELETE "+envRoute, s.handleDeleteEnvironment)
	rt.HandleFunc("GET "+envRoute+"/variables", s.handleGetVariables(scopeEnvironment))
	rt.HandleFunc("PATCH "+envRoute+"/variables", s.handleUpdateVariables(scopeEnvironment))
}

// apiServiceRoutes adds the routes of services themselves: settings, variables, links,
// deploys and scaling, and their databases' backups and point-in-time restore.
func (s *server) apiServiceRoutes(rt *router) {
	rt.HandleFunc("POST "+envRoute+"/services", s.handleCreateService)
	rt.HandleFunc("GET "+serviceRoute, s.handleGetService)
	rt.HandleFunc("PATCH "+serviceRoute, s.handleUpdateService)
	rt.HandleFunc("DELETE "+serviceRoute, s.handleDeleteService)
	rt.HandleFunc("GET "+serviceRoute+"/variables", s.handleGetVariables(scopeService))
	rt.HandleFunc("PATCH "+serviceRoute+"/variables", s.handleUpdateVariables(scopeService))
	rt.HandleFunc("POST "+serviceRoute+"/deployments", s.handleUpload)
	rt.HandleFunc("GET "+serviceRoute+"/deployments", s.handleListDeployments)
	rt.HandleFunc("POST "+serviceRoute+"/redeploy", s.handleRedeploy)
	rt.HandleFunc("POST "+serviceRoute+"/deploy-image", s.handleDeployImage)
	rt.HandleFunc("POST "+serviceRoute+"/scale", s.handleScale)
	rt.HandleFunc("POST "+serviceRoute+"/restart", s.handleRestart)
	rt.HandleFunc("POST "+serviceRoute+"/rebuild", s.handleRebuild)
	rt.HandleFunc("GET "+serviceRoute+"/backups", s.handleListBackups)
	rt.HandleFunc("POST "+serviceRoute+"/backups", s.handleStartBackup)
	rt.HandleFunc("GET /v1/backups/{id}", s.handleGetBackup)
	rt.HandleFunc("GET "+serviceRoute+"/pitr", s.handlePITR)
	rt.HandleFunc("PUT "+serviceRoute+"/pitr", s.handleSetPITR)
	rt.HandleFunc("POST "+serviceRoute+"/pitr/restore", s.handleRestorePITR)
	rt.HandleFunc("POST /v1/backups/{id}/restore", s.handleRestore)
}

// apiServiceOpsRoutes adds the routes for operating a running service: logs, job runs,
// volumes, metrics and alerts, shells, engine administration and custom domains.
func (s *server) apiServiceOpsRoutes(rt *router) {
	rt.HandleFunc("GET "+serviceRoute+"/logs", s.handleServiceLogs)
	rt.HandleFunc("GET "+serviceRoute+"/logs/search", s.handleSearchServiceLogs)
	rt.HandleFunc("GET "+envRoute+"/logs/search", s.handleSearchEnvLogs)
	rt.HandleFunc("POST "+serviceRoute+"/runs", s.handleStartRun)
	rt.HandleFunc("GET "+serviceRoute+"/runs", s.handleListRuns)
	rt.HandleFunc("GET "+serviceRoute+"/operations", s.handleListOps)
	rt.HandleFunc("GET "+serviceRoute+"/volumes", s.handleListVolumes)
	rt.HandleFunc("POST "+serviceRoute+"/volumes", s.handleAddVolume)
	rt.HandleFunc("DELETE "+serviceRoute+"/volumes", s.handleRemoveVolume)
	rt.HandleFunc("PATCH "+serviceRoute+"/volumes", s.handleUpdateVolume)
	rt.HandleFunc("GET "+serviceRoute+"/requests", s.handleRequests)
	rt.HandleFunc("GET "+serviceRoute+"/metrics", s.handleMetrics)
	rt.HandleFunc("GET "+serviceRoute+"/alerts", s.handleListAlerts)
	rt.HandleFunc("POST "+serviceRoute+"/alerts", s.handleAddAlert)
	rt.HandleFunc("DELETE "+serviceRoute+"/alerts/{id}", s.handleRemoveAlert)
	rt.HandleFunc("POST "+serviceRoute+"/shell", s.handleShell)
	rt.HandleFunc("POST "+serviceRoute+"/tunnel", s.handleTunnel)
	rt.HandleFunc("GET "+serviceRoute+"/terminal", s.handleTerminal)
	rt.HandleFunc("POST "+serviceRoute+"/upgrade", s.handleUpgrade)
	rt.HandleFunc("DELETE "+serviceRoute+"/old-data", s.handleDeleteOldData)
	rt.HandleFunc("GET "+serviceRoute+"/connection", s.handleConnection)
	rt.HandleFunc("GET "+serviceRoute+"/stats", s.handleStats)
	rt.HandleFunc("POST "+serviceRoute+"/vacuum", s.handleVacuum)
	rt.HandleFunc("GET "+serviceRoute+"/extensions", s.handleListExtensions)
	rt.HandleFunc("PUT "+serviceRoute+"/extensions/{name}", s.handleSetExtension)
	rt.HandleFunc("DELETE "+serviceRoute+"/extensions/{name}", s.handleSetExtension)
	rt.HandleFunc("POST "+serviceRoute+"/password/rotate", s.handleRotatePassword)
	rt.HandleFunc("GET "+serviceRoute+"/keys", s.handleKeys)
	rt.HandleFunc("PUT "+serviceRoute+"/keys", s.handleKeys)
	rt.HandleFunc("DELETE "+serviceRoute+"/keys", s.handleKeys)
	rt.HandleFunc("POST "+serviceRoute+"/domains", s.handleAddDomain)
	rt.HandleFunc("DELETE "+serviceRoute+"/domains/{hostname}", s.handleRemoveDomain)
	rt.HandleFunc("POST "+serviceRoute+"/domains/{hostname}/verify", s.handleVerifyDomain)
}

// apiDeploymentRoutes adds the routes of deployments, approvals and job runs.
func (s *server) apiDeploymentRoutes(rt *router) {
	rt.HandleFunc("GET /v1/deployments/{id}", s.handleGetDeployment)
	rt.HandleFunc("GET /v1/deployments/{id}/logs", s.handleDeploymentLogs)
	rt.HandleFunc("GET /v1/deployments/{id}/runtime-logs", s.handleRuntimeLogs)
	rt.HandleFunc("POST /v1/deployments/{id}/cancel", s.handleCancel)
	rt.HandleFunc("POST /v1/deployments/{id}/rollback", s.handleRollback)
	rt.HandleFunc("POST /v1/deployments/{id}/approve", s.handleApprove)
	rt.HandleFunc("POST /v1/deployments/{id}/reject", s.handleReject)
	rt.HandleFunc("POST /v1/deployments/{id}/promote", s.handlePromote)
	rt.HandleFunc("GET "+projectRoute+"/approvals", s.handleListApprovals)
	rt.HandleFunc("GET /v1/runs/{id}", s.handleGetRun)
	rt.HandleFunc("GET /v1/runs/{id}/logs", s.handleRunLogs)
	rt.HandleFunc("GET /v1/operations/{id}", s.handleGetOp)
	rt.HandleFunc("GET /v1/operations/{id}/logs", s.handleOpLogs)
}

// apiAccountRoutes adds the routes of accounts, API tokens, workspaces, their members
// and their notification channels.
func (s *server) apiAccountRoutes(rt *router) {
	rt.HandleFunc("POST /v1/auth/signup", s.handleSignup)
	rt.HandleFunc("POST /v1/auth/login", s.handleLogin)
	rt.HandleFunc("POST /v1/auth/login/second-factor", s.handleSecondFactor)
	rt.HandleFunc("POST /v1/auth/login/enroll", s.handleEnrollTOTP)
	rt.HandleFunc("POST /v1/auth/login/enroll/confirm", s.handleConfirmEnrollTOTP)
	rt.HandleFunc("POST /v1/auth/login/enroll/email", s.handleEnrollEmail)
	rt.HandleFunc("POST /v1/auth/login/enroll/email/send", s.handleSendEnrollEmail)
	rt.HandleFunc("POST /v1/auth/cli", s.handleStartCLIApproval)
	rt.HandleFunc("POST /v1/auth/cli/poll", s.handlePollCLIApproval)
	rt.HandleFunc("POST /v1/operator/reset-2fa", s.handleResetSecondFactor)
	rt.HandleFunc("POST /v1/auth/logout", s.handleLogout)
	rt.HandleFunc("POST /v1/auth/password/forgot", s.handleForgotPassword)
	rt.HandleFunc("POST /v1/auth/password/reset", s.handleResetPassword)
	rt.HandleFunc("POST /v1/auth/verify", s.handleVerifyEmail)
	rt.HandleFunc("POST /v1/me/verify", s.handleResendVerification)
	rt.HandleFunc("GET /v1/me", s.handleMe)
	rt.HandleFunc("PATCH /v1/me", s.handleUpdateMe)
	rt.HandleFunc("POST /v1/me/password", s.handleChangePassword)
	rt.HandleFunc("GET /v1/tokens", s.handleListTokens)
	rt.HandleFunc("POST /v1/tokens", s.handleCreateToken)
	rt.HandleFunc("DELETE /v1/tokens/{id}", s.handleDeleteToken)
	rt.HandleFunc("GET /v1/workspaces", s.handleListWorkspaces)
	rt.HandleFunc("POST /v1/workspaces", s.handleCreateWorkspace)
	rt.HandleFunc("PATCH /v1/workspace", s.handleUpdateWorkspace)
	rt.HandleFunc("GET /v1/workspace/members", s.handleMembers)
	rt.HandleFunc("POST /v1/workspace/invitations", s.handleInvite)
	rt.HandleFunc("DELETE /v1/workspace/invitations/{id}", s.handleRevokeInvite)
	rt.HandleFunc("PATCH /v1/workspace/members/{member}", s.handleSetRole)
	rt.HandleFunc("DELETE /v1/workspace/members/{member}", s.handleSetRole)
	rt.HandleFunc("POST /v1/invitations/accept", s.handleAcceptInvite)
	rt.HandleFunc("GET /v1/workspace/notifications", s.handleListChannels)
	rt.HandleFunc("POST /v1/workspace/notifications", s.handleAddChannel)
	rt.HandleFunc("DELETE /v1/workspace/notifications/{id}", s.handleRemoveChannel)
	rt.HandleFunc("POST /v1/workspace/notifications/{id}/test", s.handleTestChannel)
}

// apiGitHubRoutes adds the routes of the GitHub integration: installations, linked
// repositories, device sign-in and the webhook.
func (s *server) apiGitHubRoutes(rt *router) {
	rt.HandleFunc("GET /v1/github", s.handleGitHub)
	rt.HandleFunc("GET /v1/github/repos", s.handleGitHubRepos)
	rt.HandleFunc("DELETE /v1/github/installations/{id}", s.handleDisconnectInstallation)
	rt.HandleFunc("PUT "+serviceRoute+"/github", s.handleLinkRepo)
	rt.HandleFunc("DELETE "+serviceRoute+"/github", s.handleUnlinkRepo)
	rt.HandleFunc("POST "+serviceRoute+"/github/deploy", s.handleDeployRef)
	rt.HandleFunc("POST /v1/auth/github/device", s.handleStartDevice)
	rt.HandleFunc("POST /v1/auth/github/device/poll", s.handlePollDevice)
	rt.HandleFunc("POST /webhooks/github", s.handleGitHubWebhook)
}
