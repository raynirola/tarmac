-- What a deployment's build runs (node, next, python, laravel, docker...), as Railpack
-- detected it, for the service's icon. Empty for older builds until it's recognized.
ALTER TABLE deployments ADD COLUMN runtime text NOT NULL DEFAULT '';
