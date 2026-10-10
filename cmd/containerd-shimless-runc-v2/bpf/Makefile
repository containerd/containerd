CLANG ?= clang
LLVM_STRIP ?= llvm-strip

OUTPUT := output

VMLINUX := vmlinux/vmlinux.h
# 假设系统级libpdf头文件位于/usr/include/bpf,根据实际情况调整
INCLUDES := -I$(OUTPUT) -I/usr/include/bpf -I$(dir $(VMLINUX))

ARCH := $(shell uname -m | sed 's/x86_64/x86/' | sed 's/aarch64/arm64/')

ARCH_SUFFIX=$(shell uname -m | sed 's/x86_64/.x86_64/' | sed 's/aarch64/.aarch64/')

# quiet or not
ifeq ($(V),1)
    Q =
else
    Q = @
endif

APPS := exitsnoop

BINARIES=$(patsubst %,$(OUTPUT)/%.bpf.o,$(APPS))

.PHONY: binaries
binaries: $(BINARIES)

.PHONY: clean
clean:
	$(Q)rm -rf $(OUTPUT)

$(OUTPUT)/%.bpf.o: %.bpf.c $(wildcard %.h) $(VMLINUX) | $(OUTPUT)
	$(Q)echo $@
#	$(Q)sudo rpm -ivh --nodeps --force libbpf/libbpf-0.8.1-2.h9.eulerosv2r12$(ARCH_SUFFIX).rpm
#	$(Q)sudo rpm -ivh --nodeps --force libbpf/libbpf-devel-0.8.1-2.h9.eulerosv2r12$(ARCH_SUFFIX).rpm
	$(Q)$(CLANG) -g -02 -target bpf -D__TARGET_ARCH_$(ARCH) $(INCLUDES) -c $(filter %.c,$^) -o $@
	$(Q)$(LLVM_STRIP) -g $@

$(OUTPUT):
	$(Q)mkdir -p $@

# delete failed targets
.DELETE_ON_ERROR:

# keep intermediate targets
.SECONDARY: