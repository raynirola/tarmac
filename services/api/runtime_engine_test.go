package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSpecCreate(t *testing.T) {
	spec := InstanceSpec{Name: "c1", Image: "img", Entrypoint: "/bin/sh", Command: []string{"-c", "run"}, Network: "net",
		Aliases: []string{"web"}, Labels: []string{"tarmac.service=s1", "tarmac.service.name=web"},
		Mounts: []Mount{{Volume: "v1", Path: "/data"}}, Publish: &Publish{HostIP: "127.0.0.1", HostPort: 9000, Port: 8080},
		CPU: 0.5, MemoryMB: 256, ExtraHosts: []string{"host.docker.internal:host-gateway"}}
	c, err := spec.create()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	want := `{"Image":"img","Entrypoint":["/bin/sh"],"Cmd":["-c","run"],"Labels":{"tarmac.service":"s1","tarmac.service.name":"web"},` +
		`"ExposedPorts":{"8080/tcp":{}},"HostConfig":{"Binds":["v1:/data"],"NetworkMode":"net",` +
		`"PortBindings":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"9000"}]},"RestartPolicy":{"Name":"unless-stopped"},` +
		`"NanoCpus":500000000,"Memory":268435456,"MemorySwap":268435456,"ExtraHosts":["host.docker.internal:host-gateway"]},` +
		`"NetworkingConfig":{"EndpointsConfig":{"net":{"Aliases":["web"]}}}}`
	if string(b) != want {
		t.Errorf("create body:\n got %s\nwant %s", b, want)
	}
	// No command: the image's own. No restart for one-off runs.
	c, _ = InstanceSpec{Image: "img", NoRestart: true}.create()
	if c.Cmd != nil || c.HostConfig.RestartPolicy.Name != "" || c.NetworkingConfig != nil {
		t.Errorf("bare spec: %+v", c)
	}
}

func TestEnvFile(t *testing.T) {
	env := map[string]string{"A": "1", "B": "x=y", "KEY": "-----BEGIN-----\nabc\n-----END-----"}
	path, cleanup, err := writeEnvFile(env)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got, err := envFile(path)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{"A=1", "B=x=y", "KEY=-----BEGIN-----\nabc\n-----END-----"}
	if !slices.Equal(got, want) {
		t.Errorf("envFile = %q, want %q", got, want)
	}

	f := filepath.Join(t.TempDir(), "env")
	os.WriteFile(f, []byte("# comment\n\n  C=3\nTARMAC_TEST_FROM_ENV\nTARMAC_TEST_UNSET\n"), 0o600)
	t.Setenv("TARMAC_TEST_FROM_ENV", "here")
	got, _ = envFile(f)
	if want := []string{"C=3", "TARMAC_TEST_FROM_ENV=here"}; !slices.Equal(got, want) {
		t.Errorf("envFile = %q, want %q", got, want)
	}
}

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestDemux(t *testing.T) {
	in := append(append(frame(1, "out 1\n"), frame(2, "err\n")...), frame(1, "out 2\n")...)
	var out, errs bytes.Buffer
	if err := demux(bytes.NewReader(in), &out, &errs); err != nil {
		t.Fatal(err)
	}
	if out.String() != "out 1\nout 2\n" || errs.String() != "err\n" {
		t.Errorf("stdout %q, stderr %q", out.String(), errs.String())
	}
	if err := demux(bytes.NewReader(in[:len(in)-3]), &out, &errs); err == nil {
		t.Error("a cut-off frame should be an error")
	}
}

func TestStatsSample(t *testing.T) {
	var s containerStats
	s.CPU.CPUUsage.TotalUsage, s.CPU.SystemUsage, s.CPU.OnlineCPUs = 3e9, 20e9, 4
	s.PreCPU.CPUUsage.TotalUsage, s.PreCPU.SystemUsage = 2e9, 10e9
	s.MemoryStats.Usage, s.MemoryStats.Limit = 100<<20, 512<<20
	s.MemoryStats.Stats = map[string]uint64{"inactive_file": 30 << 20}
	s.Networks = map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	}{"eth0": {RxBytes: 10, TxBytes: 20}, "eth1": {RxBytes: 1, TxBytes: 2}}
	st := s.sample("c1")
	// 1s of CPU over 10s of all 4 cores' time: 10% of the machine, 40% of a core.
	if st.CPUPerc != 40 || st.MemBytes != 70<<20 || st.MemLimit != 512<<20 || st.NetRx != 11 || st.NetTx != 22 {
		t.Errorf("sample = %+v", st)
	}
	// No previous reading (a container that just started): no CPU figure rather than a wild one.
	s.PreCPU = cpuStats{}
	if st := s.sample("c1"); st.CPUPerc != 0 {
		t.Errorf("CPU without a previous reading = %v", st.CPUPerc)
	}
}
