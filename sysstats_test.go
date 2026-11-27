package main

import (
	"strings"
	"testing"
)

// The generator host of the 2026-11-22 runs (1 vCPU, 2 GiB, kernel 6.8):
// tcp_mem 21975 29300 43950 pages, tcp_rmem default 131072 bytes, 4 KiB pages.
// Every tunnel is read slowly, so each socket keeps its default receive buffer
// (131072 B) full. 2500 tunnels + 1 canary need 2501 * 131072 = 327,811,072 B,
// i.e. 80,032 pages, while the kernel enters memory pressure at 29,300 pages
// (120,012,800 B) and starts dropping received in-window data.
const (
	genTCPMem  = "21975\t29300\t43950\n"
	genTCPRmem = "4096\t131072\t6291456\n"
)

func TestCheckTCPMemoryBudget(t *testing.T) {
	tests := []struct {
		name     string
		tunnels  int
		tcpMem   string
		wantErr  bool
		wantText []string
	}{
		{
			name:     "50x50 workload exceeds the 2 GiB generator's budget",
			tunnels:  2500,
			tcpMem:   genTCPMem,
			wantErr:  true,
			wantText: []string{"2500 tunnels", "80032 pages", "29300 pages"},
		},
		{
			name:    "fits below the pressure threshold",
			tunnels: 900, // (900+1) * 131072 = 118,095,872 B < 120,012,800 B
			tcpMem:  genTCPMem,
		},
		{
			name:    "2500 tunnels fit once the pressure threshold covers them",
			tunnels: 2500,
			tcpMem:  "60024 80032 120048\n",
		},
		{
			name:    "one page short is reported",
			tunnels: 2500,
			tcpMem:  "60024 80031 120048\n",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkTCPMemoryBudget(tc.tunnels, tc.tcpMem, genTCPRmem, 4096)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			for _, s := range tc.wantText {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not mention %q", err, s)
				}
			}
		})
	}
}

func TestCheckTCPMemoryBudgetMalformed(t *testing.T) {
	for _, c := range []struct{ mem, rmem string }{
		{"21975 29300", genTCPRmem},
		{genTCPMem, "4096 x 6291456"},
		{"", genTCPRmem},
	} {
		if err := checkTCPMemoryBudget(2500, c.mem, c.rmem, 4096); err == nil {
			t.Errorf("tcp_mem %q tcp_rmem %q: want a parse error, got nil", c.mem, c.rmem)
		}
	}
}
