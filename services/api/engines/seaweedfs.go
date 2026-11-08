// S3-compatible object storage, with SeaweedFS: one bucket per service.

package engines

import (
	"fmt"
	"strings"
)

// init registers SeaweedFS.
func init() { Register(seaweedfs{}) }

// seaweedfs is S3-compatible object storage with one bucket per service.
type seaweedfs struct{}

// Type is "seaweedfs".
func (seaweedfs) Type() string { return "seaweedfs" }

// Category is "storage".
func (seaweedfs) Category() string { return "storage" }

// Name says what it is before what runs it.
func (seaweedfs) Name() string { return "S3-compatible object storage (SeaweedFS)" }

// Versions are the supported versions, default first.
func (seaweedfs) Versions() []string { return []string{"4.50"} }

// NewCredentials makes an access key pair and names the bucket after the service.
func (seaweedfs) NewCredentials(name string) Credentials {
	bucket := strings.ToLower(name)
	if len(bucket) < 3 { // S3 bucket names are 3-63 characters
		bucket += "-bucket"
	}
	return Credentials{"access_key": "tarmac" + Password()[:12], "secret_key": Password(), "bucket": bucket}
}

// seaweedS3Config starts the server. Its S3 gateway reads its one identity, the app's,
// from a JSON file written from the environment at start: reading, writing, listing and
// tagging in the service's bucket, and nothing else (no Admin: no other buckets, no
// creating or deleting them). The platform manages the bucket with weed shell inside the
// container, which needs no identity. Only the S3 gateway listens on the network
// (seaweedBind): the master, volume and filer servers, which take no credentials, listen
// on the container's loopback, where the gateway and weed shell reach them.
const seaweedS3Config = `printf '{"identities":[{"name":"app","credentials":[{"accessKey":"%s","secretKey":"%s"}],` +
	`"actions":["Read:%s","Write:%s","List:%s","Tagging:%s"]}]}' "$S3_ACCESS_KEY" "$S3_SECRET_KEY" "$S3_BUCKET" "$S3_BUCKET" "$S3_BUCKET" "$S3_BUCKET" > /etc/tarmac-s3.json && ` +
	`exec weed server -dir=/data ` + seaweedBind + ` -s3 -s3.port=8333 -s3.config=/etc/tarmac-s3.json`

// seaweedBind are weed server's addresses: every server on 127.0.0.1, under which they
// also find each other, except the S3 gateway, on every interface.
const seaweedBind = `-ip=127.0.0.1 -ip.bind=127.0.0.1 -s3.ip.bind=0.0.0.0`

// seaweedMaster is the master server's address inside the container, for weed shell.
const seaweedMaster = "127.0.0.1:9333"

// Container runs a single SeaweedFS server with its S3 gateway on port 8333.
func (seaweedfs) Container(version string, c Credentials) Container {
	return Container{
		Image:      "chrislusf/seaweedfs:" + version,
		Port:       8333,
		DataDir:    "/data",
		Entrypoint: "/bin/sh",
		Args:       []string{"-c", seaweedS3Config},
		Env:        map[string]string{"S3_ACCESS_KEY": c["access_key"], "S3_SECRET_KEY": c["secret_key"], "S3_BUCKET": c["bucket"]},
	}
}

// ReadyCheck succeeds once the S3 port accepts connections.
func (seaweedfs) ReadyCheck(Credentials) []string {
	return []string{"nc", "-z", "127.0.0.1", "8333"}
}

// InitCommands creates the bucket, then succeeds only once it's listed.
func (seaweedfs) InitCommands(c Credentials) [][]string {
	shell := " | weed shell -master=" + seaweedMaster + " 2>/dev/null"
	return [][]string{{"sh", "-c", "echo 's3.bucket.create -name " + c["bucket"] + "'" + shell + " >/dev/null; " +
		"echo 's3.bucket.list'" + shell + " | grep -qw " + c["bucket"]}}
}

// URL is the S3 endpoint; credentials and bucket are separate variables.
func (seaweedfs) URL(_ Credentials, host string, port int) string {
	return fmt.Sprintf("http://%s", hostPort(host, port))
}

// AppEnv gives apps the endpoint, bucket and keys under the AWS SDKs' names, and
// Laravel's s3 disk's.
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

// Settings are the bucket's lifecycle rule, object_ttl: objects written after it's set are deleted
// once they're that old. SeaweedFS applies TTLs when objects are written, so existing
// objects keep the TTL they were written with.
func (seaweedfs) Settings() []Setting {
	return []Setting{
		{Key: "object_ttl", Description: "delete objects this long after they're written, e.g. 30d, 12h, 1y ('' = keep)", Default: "", Pattern: `^([0-9]{1,4}[mhdwMy])?$`},
	}
}

// Configure does nothing: ApplyCommands sets everything on the running server.
func (seaweedfs) Configure(*Container, Credentials, map[string]string) {}

// ApplyCommands sets or removes the bucket's TTL with weed shell's fs.configure.
func (seaweedfs) ApplyCommands(c Credentials, s map[string]string) [][]string {
	rule := "fs.configure -locationPrefix=/buckets/" + c["bucket"] + "/ -delete -apply"
	if ttl := s["object_ttl"]; ttl != "" {
		rule = "fs.configure -locationPrefix=/buckets/" + c["bucket"] + "/ -ttl=" + ttl + " -apply"
	}
	return [][]string{{"sh", "-c", "echo '" + rule + "' | weed shell -master=" + seaweedMaster + " 2>&1 | grep -qv -i error"}}
}
