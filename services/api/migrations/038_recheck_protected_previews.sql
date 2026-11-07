-- Previews of protected environments are checked again for secrets they hold from their
-- base (dropPreviewSecrets, github_preview_secrets.go): earlier checks only looked for
-- copied secret variables, and previews checked before then also got the project's
-- secret shared variables, which they keep in their running containers and recorded
-- configs until checked again.
UPDATE pr_previews x SET secrets_checked = false FROM environments b
WHERE b.id = x.base_env_id AND b.protected;
