package wire

import (
	"encoding/json"
	"time"
)

type Command string

const (
	CmdADD           Command = "ADD"
	CmdDEL           Command = "DEL"
	CmdCHECK         Command = "CHECK"
	CmdSTATUS        Command = "STATUS"
	CmdGC            Command = "GC"
	CmdListOrphans   Command = "LIST_ORPHANS"
	CmdRecoverOrphan Command = "RECOVER_ORPHAN"
	CmdLIVE          Command = "LIVE"

	GCComplete = "gc-v1"
)

// for the UDS transport we also add the CMD to the header
type Request struct {
	Cmd            Command         `json:"cmd"`
	TraceID        string          `json:"trace_id"`
	CNIVersion     string          `json:"cniVersion"`
	ContainerID    string          `json:"container_id"`
	NetNS          string          `json:"netns"`
	IfName         string          `json:"ifname"`
	PodName        string          `json:"pod_name,omitempty"`
	PodNamespace   string          `json:"pod_namespace,omitempty"`
	PodUID         string          `json:"pod_uid,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds"`
	IdemKey        string          `json:"idem_key"`
	GCInput        json.RawMessage `json:"gc_input,omitempty"`
	Orphan         *Orphan         `json:"orphan,omitempty"`
	Sandboxes      []Sandbox       `json:"sandboxes,omitempty"`
}

// Orphan describes a candidate, never permission to remove it. AllocatedAt
// and age are unknown for allocations persisted by older daemons.
type Orphan struct {
	ContainerID string    `json:"containerID"`
	IfName      string    `json:"ifname"`
	PodUID      string    `json:"podUID"`
	IP          string    `json:"ip"`
	AllocatedAt time.Time `json:"allocatedAt,omitzero"`
	AgeSeconds  *int64    `json:"ageSeconds"`
}

type OrphanReport struct {
	Owners  []Orphan `json:"owners"`
	Warning string   `json:"warning,omitempty"`
}

// Sandbox is the minimum inventory needed to cross-check the local runtime.
type Sandbox struct {
	ID     string `json:"id"`
	PodUID string `json:"podUID"`
}

type Response struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	// For ADD: a CNI current.Result JSON blob
	Result json.RawMessage `json:"result,omitempty"`
}
