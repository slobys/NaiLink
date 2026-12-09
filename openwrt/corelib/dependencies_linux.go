// SPDX-License-Identifier: AGPL-3.0-only
package routercore

import (
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// A small, read-only request works for built-in and modular kernels without
// dumping or modifying the shared connection table.
func ConntrackNetlinkAvailable() bool {
	const ctGetStatsCPU = 4 // IPCTNL_MSG_CT_GET_STATS_CPU in linux/netfilter/nfnetlink_conntrack.h
	const messageType = int(netlink.ConntrackTable)<<8 | ctGetStatsCPU
	socket, err := nl.GetNetlinkSocketAt(netns.None(), netns.None(), unix.NETLINK_NETFILTER)
	if err != nil {
		return false
	}
	defer socket.Close()
	if err = socket.SetReceiveTimeout(&unix.Timeval{Sec: 2}); err != nil {
		return false
	}
	request := nl.NewNetlinkRequest(messageType, unix.NLM_F_DUMP)
	request.Sockets = map[int]*nl.SocketHandle{unix.NETLINK_NETFILTER: {Socket: socket}}
	request.AddData(&nl.Nfgenmsg{NfgenFamily: unix.AF_UNSPEC, Version: nl.NFNETLINK_V0})
	reply, err := request.Execute(unix.NETLINK_NETFILTER, uint16(messageType))
	return err == nil && len(reply) > 0
}
