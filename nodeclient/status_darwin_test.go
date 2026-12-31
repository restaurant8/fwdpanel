//go:build darwin

package main

import "testing"

func TestDarwinCounters(t *testing.T) {
	const network = `Name Mtu Network Address Ipkts Ierrs Ibytes Opkts Oerrs Obytes Coll
lo0 16384 <Link#1> 77 0 900 88 0 1200 0
en0 1500 <Link#2> 00:00:00:00:00:00 90 0 700 91 0 450 0
en0 1500 192.0.2 192.0.2.1 90 0 700 91 0 450 0
en1* 1500 <Link#3> 00:00:00:00:00:00 10 0 100 10 0 100 0
utun1 1500 <Link#4> 10 0 10 11 0 70 0`
	if r, w, ok := parseDarwinTraffic(network, nil); !ok || r != 710 || w != 520 {
		t.Fatal(r, w, ok)
	}
	if r, w, ok := parseDarwinTraffic(network, []string{"lo0"}); !ok || r != 900 || w != 1200 {
		t.Fatal(r, w, ok)
	}
	if _, _, ok := parseDarwinTraffic(network, []string{"missing"}); ok {
		t.Fatal("missing interface")
	}
	const mem = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free: 8.
Pages active: 5.
Pages wired down: 3.
Pages occupied by compressor: 1.`
	if used, total := darwinMemory(mem, 32*16384); used != 9*16384 || total != 32*16384 {
		t.Fatal(used, total)
	}
	if _, total := darwinMemory("not available", 12345); total != 0 {
		t.Fatal("unsupported reading")
	}
}
