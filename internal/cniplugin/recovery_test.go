package cniplugin

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"
	"github/misokube/pkg/wire"
)

func TestRuntimeGCDispatchRequiresVersion11(t *testing.T) {
	t.Setenv("CNI_COMMAND", "GC")
	t.Setenv("CNI_PATH", "/opt/cni/bin")
	original := os.Stdin
	defer func() { os.Stdin = original }()
	called := false
	for _, v := range []string{"0.4.0", "1.1.0"} {
		stdin, err := os.CreateTemp(t.TempDir(), "cni")
		if err != nil {
			t.Fatal(err)
		}
		config := `{"name":"tenantcni","type":"tenantcni","cniVersion":"` + v + `","cni.dev/valid-attachments":[]}`
		if _, err := stdin.WriteString(config); err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		os.Stdin = stdin
		e := skel.PluginMainFuncsWithError(skel.CNIFuncs{GC: func(args *skel.CmdArgs) error {
			called = true
			if string(args.StdinData) != config {
				t.Fatal("dispatcher changed GC input")
			}
			return nil
		}}, version.All, "")
		stdin.Close()
		if v == "0.4.0" && (called || e == nil || e.Code != types.ErrIncompatibleCNIVersion) {
			t.Fatalf("unexpected 0.4.0 GC dispatch: %v", e)
		}
		if v == "1.1.0" && (!called || e != nil) {
			t.Fatalf("unexpected 1.1.0 GC dispatch: %v", e)
		}
	}
}

func TestGCForwardsEvidenceAndRejectsLegacyAcknowledgment(t *testing.T) {
	args := &skel.CmdArgs{StdinData: []byte(`{"name":"tenantcni","type":"tenantcni","cniVersion":"1.1.0","cni.dev/valid-attachments":[{"containerID":"id","ifname":"eth0"}]}`)}
	var out bytes.Buffer
	invoke := func(opt Options) error { return GC(args, &out, opt) }
	req, err := exchange(t, wire.Response{OK: true, Code: wire.GCComplete}, invoke)
	if err != nil || req.Cmd != wire.CmdGC || !bytes.Equal(args.StdinData, req.GCInput) || out.Len() != 0 {
		t.Fatalf("GC lost evidence or produced CNI output: %+v %v", req, err)
	}
	if _, err := exchange(t, wire.Response{OK: true, Message: "gc ok"}, invoke); err == nil {
		t.Fatal("GC silently succeeded against legacy daemon")
	}
}

func TestOperatorRecoveryUsesFreshInventoryAndExactTarget(t *testing.T) {
	list := wire.Response{OK: true, Result: []byte(`{"owners":[{"containerID":"box","ifname":"eth0","podUID":"gone","ip":"10.0.0.3","ageSeconds":null}]}`)}
	var out bytes.Buffer
	req, err := exchange(t, list, func(opt Options) error {
		return RecoveryCommand([]string{"--list-orphans"}, &out, opt)
	})
	if err != nil || req.Cmd != wire.CmdListOrphans || !bytes.Equal(bytes.TrimSpace(out.Bytes()), list.Result) {
		t.Fatalf("operator report %+v %q %v", req, out.String(), err)
	}
	args := []string{"--recover-orphan", "box", "eth0", "gone", "10.0.0.3"}
	sandbox := wire.Sandbox{ID: "other", PodUID: "alive"}
	requests, err := exchanges(t, []wire.Response{list, {OK: true}}, func(opt Options) error {
		return runRecovery(args, io.Discard, opt, func() ([]wire.Sandbox, error) {
			return []wire.Sandbox{sandbox}, nil
		})
	})
	recover := requests[1]
	if err != nil || requests[0].Cmd != wire.CmdListOrphans || recover.Cmd != wire.CmdRecoverOrphan ||
		recover.Orphan == nil || recover.Orphan.PodUID != "gone" || len(recover.Sandboxes) != 1 || recover.Sandboxes[0] != sandbox {
		t.Fatalf("bad recovery request: %+v %v", requests, err)
	}
	failure := errors.New("runtime unavailable")
	_, err = exchange(t, list, func(opt Options) error {
		return runRecovery(args, io.Discard, opt, func() ([]wire.Sandbox, error) { return nil, failure })
	})
	if !errors.Is(err, failure) {
		t.Fatalf("recovered without CRI data: %v", err)
	}
	args[3] = "wrong"
	_, err = exchange(t, list, func(opt Options) error {
		return runRecovery(args, io.Discard, opt, func() ([]wire.Sandbox, error) { t.Fatal("queried CRI for unknown owner"); return nil, nil })
	})
	if err == nil {
		t.Fatal("accepted unknown owner")
	}
}

func TestCRISandboxListCannotBeEmptyOrAmbiguous(t *testing.T) {
	for _, bad := range []string{"", `{}`, `{"items":null}`, `{"items":[]}`, `{"items":[{}]}`, `{"items":[{"id":"a"}]}`,
		`{"items":[{"id":"a","metadata":{"uid":"p","uid":"q"}}]}`,
		`{"items":[{"id":"a","metadata":{"uid":"p"}}],"continue":"next"}`,
		`{"items":null,"items":[{"id":"a","metadata":{"uid":"p"}}]}`,
	} {
		if _, err := decodeSandboxes([]byte(bad)); err == nil {
			t.Errorf("accepted CRI inventory %q", bad)
		}
	}
	got, err := decodeSandboxes([]byte(`{"items":[{"id":"sandbox","metadata":{"uid":"pod","name":"old"},"state":"SANDBOX_NOTREADY"}]}`))
	if err != nil || len(got) != 1 || got[0].ID != "sandbox" || got[0].PodUID != "pod" {
		t.Fatalf("lost non-ready sandbox: %+v %v", got, err)
	}
}
