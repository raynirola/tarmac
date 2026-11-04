package engines

import (
	"fmt"
	"strings"
)

func init() { Register(seaweedfs{}) }

// seaweedfs is S3-compatible object storage with one bucket per service.
type seaweedfs struct{}

func (seaweedfs) Type() string       { return "seaweedfs" }
func (seaweedfs) Category() string   { return "storage" }
func (seaweedfs) Name() string       { return "S3-compatible object storage (SeaweedFS)" }
func (seaweedfs) Versions() []string { return []string{"4.50"} }

func (seaweedfs) NewCredentials(name string) Credentials {
	bucket := strings.ToLower(name)
	if len(bucket) < 3 { // S3 bucket names are 3-63 characters
		bucket += "-bucket"
	}
	return Credentials{"access_key": "tarmac" + Password()[:12], "secret_key": Password(), "bucket": bucket}
}

// The S3 gateway reads its credentials from a JSON file, written from the environment at start.
const seaweedS3Config = `printf '{"identities":[{"name":"tarmac","credentials":[{"accessKey":"%s","secretKey":"%s"}],` +
	`"actions":["Admin","Read","Write","List","Tagging"]}]}' "$S3_ACCESS_KEY" "$S3_SECRET_KEY" > /etc/tarmac-s3.json && ` +
	`exec weed server -dir=/data -ip.bind=0.0.0.0 -s3 -s3.port=8333 -s3.config=/etc/tarmac-s3.json`

func (seaweedfs) Container(version string, c Credentials) Container {
	return Container{
		Image:      "chrislusf/seaweedfs:" + version,
		Port:       8333,
		DataDir:    "/data",
		Entrypoint: "/bin/sh",
		Args:       []string{"-c", seaweedS3Config},
		Env:        map[string]string{"S3_ACCESS_KEY": c["access_key"], "S3_SECRET_KEY": c["secret_key"]},
	}
}

func (seaweedfs) ReadyCheck(Credentials) []string {
	return []string{"nc", "-z", "127.0.0.1", "8333"}
}

// InitCommands creates the bucket, then succeeds only once it's listed.
func (seaweedfs) InitCommands(c Credentials) [][]string {
	shell := " | weed shell -master=localhost:9333 2>/dev/null"
	return [][]string{{"sh", "-c", "echo 's3.bucket.create -name " + c["bucket"] + "'" + shell + " >/dev/null; " +
		"echo 's3.bucket.list'" + shell + " | grep -qw " + c["bucket"]}}
}

func (seaweedfs) URL(_ Credentials, host string, port int) string {
	return fmt.Sprintf("http://%s", hostPort(host, port))
}

func (s seaweedfs) AppEnv(c Credentials, host string, port int) map[string]string {
	endpoint := s.URL(c, host, port)
	return map[string]string{
		"S3_ENDPOINT":           endpoint,
		"S3_BUCKET":             c["bucket"],
		"AWS_ACCESS_KEY_ID":     c["access_key"],
		"AWS_SECRET_ACCESS_KEY": c["secret_key"],
		"AWS_DEFAULT_REGION":    "us-east-1",
		// Laravel's s3 disk
		"AWS_BUCKET":                  c["bucket"],
		"AWS_ENDPOINT":                endpoint,
		"AWS_USE_PATH_STYLE_ENDPOINT": "true",
	}
}

// object_ttl is the bucket's lifecycle rule: objects written after it's set are deleted
// once they're that old. SeaweedFS applies TTLs when objects are written, so existing
// objects keep the TTL they were written with.
func (seaweedfs) Settings() []Setting {
	return []Setting{
		{Key: "object_ttl", Description: "delete objects this long after they're written, e.g. 30d, 12h, 1y ('' = keep)", Default: "", Pattern: `^([0-9]{1,4}[mhdwMy])?$`},
	}
}

func (seaweedfs) Configure(*Container, Credentials, map[string]string) {}

func (seaweedfs) ApplyCommands(c Credentials, s map[string]string) [][]string {
	rule := "fs.configure -locationPrefix=/buckets/" + c["bucket"] + "/ -delete -apply"
	if ttl := s["object_ttl"]; ttl != "" {
		rule = "fs.configure -locationPrefix=/buckets/" + c["bucket"] + "/ -ttl=" + ttl + " -apply"
	}
	return [][]string{{"sh", "-c", "echo '" + rule + "' | weed shell -master=localhost:9333 2>&1 | grep -qv -i error"}}
}
