// Checking the images users deploy (image.go). A reference is read the way Docker
// reads it, so "nginx", "docker.io/library/nginx" and "index.docker.io/library/nginx:latest"
// are one image, and is then refused if it names the platform's own images, an image
// ID rather than a name, or a registry that isn't on the public internet. Accepted
// references are always pulled by their full name (or the digest a pull pinned them
// to), never matched against what a node already holds: a node holds every workspace's
// builds.

package main

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"time"
)

// imageReference is an image reference in Docker's normalised form: registry domain,
// repository path, and a tag and/or digest.
type imageReference struct {
	Domain string // e.g. docker.io, ghcr.io, registry.example.com:5000
	Path   string // e.g. library/nginx, acme/web
	Tag    string // e.g. latest; empty when only a digest is given
	Digest string // e.g. sha256:...; empty for a tag
}

// Name is the reference's full repository name, e.g. docker.io/library/nginx.
func (r imageReference) Name() string { return r.Domain + "/" + r.Path }

// String is the full normalised reference, e.g. docker.io/library/nginx:1.27.
func (r imageReference) String() string {
	s := r.Name()
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// Host is the registry's host, without its port.
func (r imageReference) Host() string {
	if h, _, err := net.SplitHostPort(r.Domain); err == nil {
		return h
	}
	return r.Domain
}

// errNotAnImage is why a string isn't an image reference at all.
func errNotAnImage(s string) error {
	return badRequestf("%q isn't an image to pull, e.g. nginx:1.27 or ghcr.io/acme/web:1.4", s)
}

// parseImageRef reads s as Docker does (distribution/reference's normalisation): a
// first component with a dot or port, or "localhost", is the registry; otherwise
// it's Docker Hub, where one-part names are under library/. No tag or digest means
// :latest.
func parseImageRef(s string) (imageReference, error) {
	if !imageRef.MatchString(s) {
		return imageReference{}, errNotAnImage(s)
	}
	var r imageReference
	name := s
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name, r.Digest = name[:i], name[i+1:]
	}
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name, r.Tag = name[:i], name[i+1:]
	}
	r.Domain, r.Path = splitImageDomain(name)
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// splitImageDomain splits a repository name into its registry domain and path, with
// Docker Hub's defaults filled in.
func splitImageDomain(name string) (domain, path string) {
	i := strings.IndexByte(name, '/')
	if i < 0 || (!strings.ContainsAny(name[:i], ".:") && name[:i] != "localhost") {
		domain, path = "docker.io", name
	} else {
		domain, path = name[:i], name[i+1:]
	}
	if domain == "index.docker.io" {
		domain = "docker.io"
	}
	if domain == "docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	return domain, path
}

// looksLikeImageID reports whether s is, or could be read by Docker as, an image ID:
// sha256:<hex>, or a bare hex string (Docker resolves a short one as an ID prefix).
func looksLikeImageID(s string) bool {
	if strings.HasPrefix(s, "sha256:") {
		return true
	}
	return !strings.ContainsAny(s, "/:@") && strings.Trim(s, "0123456789abcdef") == ""
}

// platformRepository reports whether a repository path is the platform's own: images
// it builds are named tarmac/<service>:<deployment>, on any registry.
func platformRepository(path string) bool {
	return path == "tarmac" || strings.HasPrefix(path, "tarmac/")
}

// normaliseImageRef checks a user's image reference without looking anything up, and
// returns it in full: refused are image IDs, the platform's own images, and registries
// that are local or private by their name or address.
func normaliseImageRef(s string) (imageReference, error) {
	if looksLikeImageID(s) {
		return imageReference{}, badRequestf("%q looks like an image ID; give the image's full name, like docker.io/library/nginx:1.27", s)
	}
	r, err := parseImageRef(s)
	if err != nil {
		return imageReference{}, err
	}
	if platformRepository(r.Path) {
		return imageReference{}, badRequestf("%q is reserved; deploy your own image, or your source", s)
	}
	if platformRegistry(r.Domain) || !publicHostName(r.Host()) {
		return imageReference{}, notPublicRegistry(s)
	}
	return r, nil
}

// notPublicRegistry is the error for an image on a registry users can't pull from.
func notPublicRegistry(s string) error {
	return badRequestf("%q isn't on a public registry; images are pulled from public registries such as Docker Hub or ghcr.io", s)
}

// platformRegistry reports whether a registry domain is one the platform itself runs
// (its image registry, as the API, Docker and the nodes reach it).
func platformRegistry(domain string) bool {
	for _, own := range []string{registryHere, env("REGISTRY_URL", "localhost:5050"), fleet.cfg.Relay.Registry} {
		if own != "" && strings.EqualFold(domain, own) {
			return true
		}
	}
	return false
}

// publicHostName reports whether a registry host can only be a public one by its
// form: not localhost, a single-label or local-only name, or an IP literal outside
// the public internet. Names that pass are still resolved (checkRegistryHost).
func publicHostName(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicAddr(ip)
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false // localhost, a container or machine name
	}
	switch labels[len(labels)-1] {
	case "localhost", "local", "internal", "lan", "home", "corp", "intranet", "private", "test", "invalid", "example", "localdomain":
		return false
	}
	if strings.HasSuffix(host, ".home.arpa") {
		return false
	}
	// A real top-level domain is letters (or punycode). Anything else, like 127.1 or
	// 0x7f.0x1, is an address some resolvers read as an IP.
	tld := labels[len(labels)-1]
	if strings.HasPrefix(tld, "xn--") {
		return true
	}
	return tld != "" && strings.Trim(tld, "abcdefghijklmnopqrstuvwxyz") == ""
}

// nonPublicPrefixes are address ranges beyond netip's own classes that aren't the
// public internet: this network, carrier-grade NAT (and Tailscale), IETF protocol
// assignments, benchmarking, documentation, reserved, and IPv6 documentation and
// discard prefixes.
var nonPublicPrefixes = func() []netip.Prefix {
	var ps []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "100::/64", "2001:db8::/32", "fec0::/10"} {
		ps = append(ps, netip.MustParsePrefix(s))
	}
	return ps
}()

// nat64Prefix is the well-known NAT64 prefix, whose addresses carry an IPv4 one.
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// publicAddr reports whether an address is on the public internet: not loopback,
// private, link-local (cloud metadata), multicast, unspecified or reserved, also when
// wrapped in IPv6.
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if nat64Prefix.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.Is4() && ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// wellKnownRegistries are public registries whose names aren't looked up before a
// pull: they're public by definition, and it saves a lookup per pull.
var wellKnownRegistries = map[string]bool{
	"docker.io": true, "registry-1.docker.io": true, "ghcr.io": true, "quay.io": true, "gcr.io": true,
	"public.ecr.aws": true, "mcr.microsoft.com": true, "registry.gitlab.com": true, "registry.k8s.io": true,
	"cgr.dev": true, "docker.elastic.co": true, "nvcr.io": true,
}

// lookupRegistryIPs resolves a registry host; a variable so tests can stand in for DNS.
var lookupRegistryIPs = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// checkRegistryHost refuses a registry whose name resolves to an address that isn't
// public (or doesn't resolve), so a public-looking name can't point a pull at a
// node's loopback or private network. Nodes resolve the name again when they pull;
// this narrows, rather than closes, a name that changes its answer in between.
func checkRegistryHost(ctx context.Context, r imageReference, shown string) error {
	host := r.Host()
	if wellKnownRegistries[host] {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !publicAddr(ip) {
			return notPublicRegistry(shown)
		}
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := lookupRegistryIPs(lctx, host)
	if err != nil || len(ips) == 0 {
		return badRequestf("couldn't find the registry %s for %q; check the image's name", host, shown)
	}
	for _, ip := range ips {
		if !publicAddr(ip) {
			return notPublicRegistry(shown)
		}
	}
	return nil
}

// checkPullImage checks a user's image reference, looking up its registry too, and
// returns its full normalised form: what is stored, pulled and run.
func checkPullImage(ctx context.Context, s string) (string, error) {
	r, err := normaliseImageRef(s)
	if err != nil {
		return "", err
	}
	if err := checkRegistryHost(ctx, r, s); err != nil {
		return "", err
	}
	return r.String(), nil
}

// checkServiceImage checks that an image a deployment of svc is to run is svc's own:
// one the platform built for svc, or a registry image a user could deploy. Rollbacks,
// redeploys and resumed deployments reuse stored images, so they're checked again.
func checkServiceImage(svc Service, image string) error {
	if builtHere(image) {
		if !strings.HasPrefix(image, imageName(svc, "")) {
			return badRequestf("that image belongs to another service; deploy %s's own source or an image from a registry", svc.Name)
		}
		return nil
	}
	_, err := normaliseImageRef(image)
	return err
}

// runImage is the reference a container of a registry image starts from: its full
// normalised form, so Docker never reads it as a local tag or image ID. Images built
// here, and anything that doesn't parse (refused before it gets this far), are as given.
func runImage(image string) string {
	if builtHere(image) {
		return image
	}
	if r, err := parseImageRef(image); err == nil && !looksLikeImageID(image) {
		return r.String()
	}
	return image
}

// pinnedImage is the digest form (name@sha256:...) of a registry image just pulled on
// ctx's node, read from the digests Docker recorded for it; the reference as given when
// it has a digest already or none is recorded. Every replica, rollback and run then
// starts from exactly that content.
func pinnedImage(ctx context.Context, image string) string {
	r, err := parseImageRef(image)
	if err != nil || r.Digest != "" {
		return image
	}
	for _, rd := range runner.ImageDigests(ctx, r.String()) {
		d, err := parseImageRef(rd)
		if err == nil && d.Digest != "" && d.Name() == r.Name() {
			return imageReference{Domain: r.Domain, Path: r.Path, Digest: d.Digest}.String()
		}
	}
	return image
}
