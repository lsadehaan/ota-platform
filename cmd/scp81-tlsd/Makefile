# scp81-tlsd: TLS-PSK terminator for the SCP81 admin server (needs libssl-dev).
CC      ?= cc
CFLAGS  ?= -O2 -g
CFLAGS  += -std=c11 -Wall -Wextra -Wformat=2 -Wshadow -Wconversion -Wno-sign-conversion \
           -Werror -D_FORTIFY_SOURCE=2 -fstack-protector-strong -fPIE
LDFLAGS += -pie -Wl,-z,relro,-z,now
LDLIBS  += -lssl -lcrypto -lpthread

scp81-tlsd: scp81-tlsd.c
	$(CC) $(CFLAGS) $(LDFLAGS) -o $@ $< $(LDLIBS)

.PHONY: clean asan
clean:
	rm -f scp81-tlsd scp81-tlsd-asan

# AddressSanitizer + UBSan build for the interop tests.
asan: scp81-tlsd.c
	$(CC) -std=c11 -O1 -g -Wall -Wextra -fsanitize=address,undefined -fno-omit-frame-pointer -o scp81-tlsd-asan $< $(LDLIBS)
