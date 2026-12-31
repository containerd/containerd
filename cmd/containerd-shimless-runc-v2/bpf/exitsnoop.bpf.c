#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>

char LICENSE[] SEC("license") = "Dual BSD/GPL";

struct pid_ns {
	__u64 dev;
	__u64 ino;
};

struct trace_task {
	__u64 id;
	struct pid_ns ns;
};

struct exit_status {
	__u32 pid;
	int exit_code;
	__u64 exited_time;
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, pid_t);
    __type(value, struct trace_task);
} tracing_tasks SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, __u64);
    __type(value, struct exit_status);
} exited_events SEC(".maps");

SEC("raw_tracepoint/sched_process_exit")
int handle_sched_process_exit(void* ctx) {

    struct trace_task *rt;
    u64 id;
    pid_t pid, tid;
    int err;

    id = bpf_get_current_pid_tgid();
    pid = id >> 32;
    tid = (u32)id;
    if (pid != tid)
        return 0;

    rt = (struct trace_task *)bpf_map_lookup_elem(&tracing_tasks, &pid);
    if (!rt)
        return 0;

    struct bpf_pidns_info nsdata;
    // check pid namespace
    err = bpf_get_ns_current_pid_tgid(
		    rt->ns.dev,
		    rt->ns.ino,
		    &nsdata,
		    sizeof(struct bpf_pidns_info));
    if (err != 0)
	    return 0;

    struct task_struct *task;
    struct exit_status status;
    __builtin_memset(&status, 0, sizeof(struct exit_status));
    task = (struct task_struct *)bpf_get_current_task();
    status.pid = pid;
    status.exit_code = BPF_CORE_READ(task, exit_code);
    bpf_printk("pid is %d, exit code is : %d\n",status.pid, status.exit_code);
    status.exited_time = bpf_ktime_get_ns();
    bpf_map_update_elem(&exited_events, &rt->id, &status, BPF_NOEXIST);
    bpf_map_delete_elem(&tracing_tasks, &pid);
    return 0;
}