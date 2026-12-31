package addressagent

import (
	"net"
	"net/netip"
	"slices"
)

// gratuitousARP is the Ethernet frame that broadcasts ip is at mac (RFC 5227's ARP announcement).
func gratuitousARP(mac net.HardwareAddr, ip netip.Addr) []byte {
	return slices.Concat(
		[]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, mac, []byte{0x08, 0x06}, // to everyone, from mac, ARP
		[]byte{0, 1, 0x08, 0, 6, 4, 0, 1},                // Ethernet, IPv4, their address lengths, request
		mac, ip.AsSlice(), make([]byte, 6), ip.AsSlice(), // sender, target
	)
}
