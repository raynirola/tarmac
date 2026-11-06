// Tests for reading a container's stats as docker stats shows them (runtime_logs.go).

package main

import "testing"

// TestStatsSample checks CPU against the previous reading, memory less reclaimable
// cache, and network summed across interfaces.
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
