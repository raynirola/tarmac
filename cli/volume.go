// tarmac volume: listing, adding, resizing and removing a service's persistent
// volumes.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"text/tabwriter"
)

// volumeArgs is one tarmac volume invocation: its positional arguments (the
// verb first), the resolved target, its volumes' API path, and the flags.
type volumeArgs struct {
	pos  []string
	t    target
	path string
	name string
	size float64
}

// volumeVerbs are tarmac volume's verbs, tried in order; no arguments means list.
var volumeVerbs = []verb[volumeArgs]{
	{noneOr("list", "ls"), volumeList},
	{argsN(2, "add"), volumeAdd},
	{argsN(2, "resize"), volumeResize},
	{argsN(2, "rm"), volumeRemove},
}

// volumeCmd runs tarmac volume <verb>, or returns its usage for arguments no verb takes.
func volumeCmd(args []string) error {
	flags := flag.NewFlagSet("volume", flag.ExitOnError)
	tf := addTargetFlags(flags)
	name := flags.String("name", "", "the volume's name (add, resize: renames; default <service>-<path>)")
	size := flags.Float64("size", 0, "size limit in GB (add: default 5; resize)")
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	a := volumeArgs{pos: pos, t: t, path: t.servicePath() + "/volumes", name: *name, size: *size}
	return runVerb(volumeVerbs, pos, a,
		errors.New("usage: tarmac volume [list | add <path> [--name n] [--size GB] | resize <path> --size GB [--name n] | rm <path>]"))
}

// gbToMB converts a size in (decimal) GB to whole MB.
func gbToMB(gb float64) int { return int(gb*1000 + 0.5) }

// volumeList prints the service's volumes with their usage and limits.
func volumeList(a volumeArgs) error {
	var vols []struct {
		Name, Path string
		SizeMB     int   `json:"size_mb"`
		UsedBytes  int64 `json:"used_bytes"`
	}
	if err := getJSON(a.path, &vols); err != nil {
		return err
	}
	if len(vols) == 0 {
		fmt.Printf("%s has no volumes.\n", a.t)
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tPATH\tUSED\tLIMIT")
	for _, v := range vols {
		used := "not measured yet"
		if v.UsedBytes >= 0 {
			used = fmt.Sprintf("%.2f GB (%.0f%%)", float64(v.UsedBytes)/1e9, float64(v.UsedBytes)*100/(float64(v.SizeMB)*1e6))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%g GB\n", v.Name, v.Path, used, float64(v.SizeMB)/1000)
	}
	return w.Flush()
}

// volumeAdd adds a volume at a path; it's mounted from the next deploy.
func volumeAdd(a volumeArgs) error {
	body := map[string]any{"path": a.pos[1], "name": a.name}
	if a.size > 0 {
		body["size_mb"] = gbToMB(a.size)
	}
	if err := sendJSON(http.MethodPost, a.path, body, nil); err != nil {
		return err
	}
	fmt.Printf("Added volume %s to %s; it's mounted from the next deploy (`tarmac redeploy`).\n", a.pos[1], a.t)
	fmt.Println("Services with volumes stop the old deployment before starting a new one, so deploys have a short outage.")
	return nil
}

// volumeResize changes a volume's size limit or name; it needs at least one of them.
func volumeResize(a volumeArgs) error {
	body := map[string]any{}
	if a.name != "" {
		body["name"] = a.name
	}
	if a.size > 0 {
		body["size_mb"] = gbToMB(a.size)
	}
	if len(body) == 0 {
		return errors.New("usage: tarmac volume resize <path> --size <GB> [--name <name>]")
	}
	if err := sendJSON(http.MethodPatch, a.path+"?path="+url.QueryEscape(a.pos[1]), body, nil); err != nil {
		return err
	}
	fmt.Printf("Updated volume %s on %s.\n", a.pos[1], a.t)
	return nil
}

// volumeRemove removes a volume and follows the redeploy that unmounts it, if any.
func volumeRemove(a volumeArgs) error {
	var resp struct{ Deployment *deployment }
	if err := sendJSON(http.MethodDelete, a.path+"?path="+url.QueryEscape(a.pos[1]), nil, &resp); err != nil {
		return err
	}
	fmt.Printf("Removed volume %s from %s; its data is deleted once no deployment mounts it.\n", a.pos[1], a.t)
	if resp.Deployment != nil {
		return follow(*resp.Deployment)
	}
	return nil
}
