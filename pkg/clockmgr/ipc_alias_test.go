package clockmgr

import (
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
)

func TestAliasIPCInterface(t *testing.T) {
	alias.ClearAliases()
	t.Cleanup(alias.ClearAliases)
	alias.SetAlias("ens7f1np1", "ens7fx")
	alias.SetAlias("ens2f2np2", "ens2fx")

	cases := []struct {
		name    string
		msgType string
		iface   string
		want    string
	}{
		{"clock class hardware port", ipc.TypeClockClass, "ens7f1np1", "ens7fx"},
		{"ptp state second NIC", ipc.TypePTPState, "ens2f2np2", "ens2fx"},
		{"gnss interface", ipc.TypeGNSSState, "ens7f1np1", "ens7fx"},
		{"synce state is aliased", ipc.TypeSyncEState, "ens7f1np1", "ens7fx"},
		{"synce clock quality stays raw", ipc.TypeSyncEClockQuality, "ens7f1np1", "ens7f1np1"},
		{"unmapped interface", ipc.TypeClockClass, "ens1f0", "ens1f0"},
		{"os clock", ipc.TypeOSClockState, parserconstants.ClockRealTime, parserconstants.ClockRealTime},
		{"no interface", ipc.TypeSyncState, "", ""},
	}
	for _, tc := range cases {
		if got := aliasIPCInterface(tc.msgType, tc.iface); got != tc.want {
			t.Errorf("%s: aliasIPCInterface(%q, %q) = %q, want %q",
				tc.name, tc.msgType, tc.iface, got, tc.want)
		}
	}
}

func TestSendIPCAliasesInterface(t *testing.T) {
	alias.ClearAliases()
	t.Cleanup(alias.ClearAliases)
	alias.SetAlias("ens7f1np1", "ens7fx")

	cache := ipc.NewCache(1)
	m := &ClockManager{ipcCache: cache}
	m.sendIPC(ipc.Message{Type: ipc.TypeClockClass, Profile: "test-bc-master1", IFace: "ens7f1np1"})

	select {
	case msg := <-cache.Out():
		if msg.IFace != "ens7fx" {
			t.Fatalf("IPC IFace = %q, want %q", msg.IFace, "ens7fx")
		}
	default:
		t.Fatal("sendIPC did not emit a message")
	}
}

func TestSendIPCSyncEInterfacePolicy(t *testing.T) {
	alias.ClearAliases()
	t.Cleanup(alias.ClearAliases)
	alias.SetAlias("ens7f1np1", "ens7fx")

	cases := []struct {
		name    string
		msgType string
		want    string
	}{
		{"synce state is aliased", ipc.TypeSyncEState, "ens7fx"},
		{"synce clock quality stays raw", ipc.TypeSyncEClockQuality, "ens7f1np1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := ipc.NewCache(1)
			m := &ClockManager{ipcCache: cache}
			m.sendIPC(ipc.Message{Type: tc.msgType, Profile: "test-bc-master1", IFace: "ens7f1np1"})

			select {
			case msg := <-cache.Out():
				if msg.IFace != tc.want {
					t.Fatalf("IPC IFace = %q, want %q", msg.IFace, tc.want)
				}
			default:
				t.Fatal("sendIPC did not emit a message")
			}
		})
	}
}
