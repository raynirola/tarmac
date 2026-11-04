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
	return Credentials{"access_key": "neo" + Password()[:12], "secret_key": Password(), "bucket": bucket}
}

// The S3 gateway reads its credentials from a JSON file, written from the environment at start.
const seaweedS3Config = `printf '{"identities":[{"name":"neo","credentials":[{"accessKey":"%s","secretKey":"%s"}],` +
	`"actions":["Admin","Read","Write","List","Tagging"]}]}' "$S3_ACCESS_KEY" "$S3_SECRET_KEY" > /etc/neo-s3.json && ` +
	`exec weed server -dir=/data -ip.bind=0.0.0.0 -s3 -s3.port=8333 -s3.config=/etc/neo-s3.json`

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
