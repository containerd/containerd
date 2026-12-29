#   Copyright The containerd Authors.

#   Licensed under the Apache License, Version 2.0 (the "License");
#   you may not use this file except in compliance with the License.
#   You may obtain a copy of the License at

#       http://www.apache.org/licenses/LICENSE-2.0

#   Unless required by applicable law or agreed to in writing, software
#   distributed under the License is distributed on an "AS IS" BASIS,
#   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#   See the License for the specific language governing permissions and
#   limitations under the License.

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