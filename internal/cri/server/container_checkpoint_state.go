package server

// CRIU checkpoint/restore state annotation values shared by the CRI server and
// the live-migration control path. Kept platform-neutral because
// container_update_resources.go is built on windows as well.
const (
	criuStateKey         = "io.isulad.cri.criu-state"
	criuStateFirstCheck  = "FIRST_CKPT"
	criuStateIncremental = "INC_CKPT"
	criuStateLastCheck   = "LAST_CKPT"
)
