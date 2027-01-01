/*
 * scp81-tlsd: TLS-PSK terminator for the ota-platform SCP81 admin server.
 *
 * GlobalPlatform Amendment B / SGP.02 2.4.4: TLS 1.2 with PSK cipher suites
 * (PSK-AES128-CBC-SHA256, PSK-AES128-GCM-SHA256; PSK-NULL-SHA256 only with
 * --allow-null, a lab flag), no session tickets, no session cache (SGP.02:
 * no resumption), no renegotiation, max fragment length (RFC 6066) as the
 * client asks, down to 512.
 *
 * Per connection:
 *   1. TLS handshake under a deadline. The PSK callback asks the engine's
 *      key service (key.sock) for the PSK of the raw identity and gets a
 *      one-time ticket with it; an unknown identity aborts the handshake.
 *      A failed handshake with a known identity is reported (FAIL ticket);
 *      an established connection that ends with a fatal TLS error too (END
 *      ticket), before admin.sock closes.
 *   2. Connect to admin.sock, send "SCP81/1 <ticket> <cipher> <version>
 *      <peer> <mfl>\r\n", then relay plaintext both ways until either side
 *      closes or the idle timeout.
 *
 * The PSK lives only in the reply buffer and OpenSSL's key schedule; both
 * buffers are cleansed. PSKs are never logged: identity (sanitised) only.
 * Memory-unsafe TLS parsing of card input stays in this process, apart from
 * the engine that holds the key store.
 */
#define _GNU_SOURCE
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <getopt.h>
#include <netdb.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <pthread.h>
#include <semaphore.h>
#include <signal.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

#include <openssl/crypto.h>
#include <openssl/err.h>
#include <openssl/ssl.h>

#define MAX_IDENTITY 255
#define MAX_PSK 64
#define TICKET_LEN 32

static struct {
	const char *listen;
	char key_sock[sizeof(((struct sockaddr_un *)0)->sun_path)];
	char admin_sock[sizeof(((struct sockaddr_un *)0)->sun_path)];
	int max_conns;
	int handshake_ms;
	int idle_ms;
	int allow_null;
} cfg = {.listen = "127.0.0.1:8443", .max_conns = 1024, .handshake_ms = 10000, .idle_ms = 60000};

static sem_t free_conns;
static SSL_CTX *ctx;

struct conn {
	int fd;
	char peer[64];
	char ident[2 * 64 + 8]; /* printable identity for logs */
	char ticket[TICKET_LEN + 1];
	int known;
	int64_t deadline; /* of the handshake */
};

static void logf_(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
static void logf_(const char *fmt, ...)
{
	char ts[32];
	struct timespec now;
	struct tm tm;
	clock_gettime(CLOCK_REALTIME, &now);
	gmtime_r(&now.tv_sec, &tm);
	strftime(ts, sizeof ts, "%Y-%m-%dT%H:%M:%S", &tm);
	char line[512];
	va_list ap;
	va_start(ap, fmt);
	vsnprintf(line, sizeof line, fmt, ap);
	va_end(ap);
	fprintf(stderr, "%s.%03ldZ scp81-tlsd %s\n", ts, now.tv_nsec / 1000000, line);
}

static int64_t now_ms(void)
{
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return (int64_t)t.tv_sec * 1000 + t.tv_nsec / 1000000;
}

static void hexenc(char *out, const unsigned char *in, size_t n)
{
	static const char d[] = "0123456789abcdef";
	for (size_t i = 0; i < n; i++) {
		out[2 * i] = d[in[i] >> 4];
		out[2 * i + 1] = d[in[i] & 15];
	}
	out[2 * n] = 0;
}

static int hexval(char c)
{
	if (c >= '0' && c <= '9')
		return c - '0';
	if (c >= 'a' && c <= 'f')
		return c - 'a' + 10;
	if (c >= 'A' && c <= 'F')
		return c - 'A' + 10;
	return -1;
}

/* Printable form of an identity for logs: text if printable ASCII, else hex
 * of the first 64 bytes. */
static void printable(char *out, size_t outsz, const char *id, size_t n)
{
	int text = 1;
	for (size_t i = 0; i < n; i++)
		if ((unsigned char)id[i] < 0x20 || (unsigned char)id[i] > 0x7e || id[i] == '"')
			text = 0;
	if (n > 64)
		n = 64;
	if (text) {
		snprintf(out, outsz, "\"%.*s\"", (int)n, id);
	} else {
		char h[2 * 64 + 1];
		hexenc(h, (const unsigned char *)id, n);
		snprintf(out, outsz, "hex:%s", h);
	}
}

static int write_all(int fd, const void *buf, size_t n)
{
	const char *p = buf;
	while (n > 0) {
		ssize_t w = write(fd, p, n);
		if (w < 0) {
			if (errno == EINTR)
				continue;
			return -1;
		}
		p += w;
		n -= (size_t)w;
	}
	return 0;
}

static void set_timeouts(int fd, int ms)
{
	struct timeval tv = {.tv_sec = ms / 1000, .tv_usec = (ms % 1000) * 1000};
	setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);
	setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof tv);
}

static int unix_connect(const char *path, int timeout_ms)
{
	int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (fd < 0)
		return -1;
	set_timeouts(fd, timeout_ms);
	struct sockaddr_un sa = {.sun_family = AF_UNIX};
	snprintf(sa.sun_path, sizeof sa.sun_path, "%s", path);
	if (connect(fd, (struct sockaddr *)&sa, sizeof sa) < 0) {
		close(fd);
		return -1;
	}
	return fd;
}

static int ms_left(int64_t deadline)
{
	int64_t left = deadline - now_ms();
	return left > 0 ? (int)left : 0;
}

/* One request/reply on key.sock, over by the deadline; reply up to the first
 * newline (kept). A request fits the socket's buffer: it is one write. */
static int keysvc(const char *req, size_t reqlen, char *resp, size_t respsz, int64_t deadline)
{
	int left = ms_left(deadline);
	int fd = left ? unix_connect(cfg.key_sock, left) : -1;
	if (fd < 0)
		return -1;
	size_t got = 0;
	if ((left = ms_left(deadline)) && (set_timeouts(fd, left), write_all(fd, req, reqlen)) == 0) {
		while (got + 1 < respsz && (left = ms_left(deadline))) {
			set_timeouts(fd, left);
			ssize_t r = read(fd, resp + got, respsz - 1 - got);
			if (r < 0 && errno == EINTR)
				continue;
			if (r <= 0)
				break;
			got += (size_t)r;
			if (memchr(resp, '\n', got))
				break;
		}
	}
	close(fd);
	resp[got] = 0;
	return memchr(resp, '\n', got) ? (int)got : -1;
}

static int conn_idx;

static unsigned int psk_cb(SSL *ssl, const char *identity, unsigned char *psk, unsigned int max_psk_len)
{
	struct conn *c = SSL_get_ex_data(ssl, conn_idx);
	size_t idlen = identity ? strnlen(identity, MAX_IDENTITY + 1) : 0;
	if (!c)
		return 0;
	if (idlen == 0 || idlen > MAX_IDENTITY) {
		logf_("peer=%s handshake refused: identity of %zu bytes", c->peer, idlen);
		return 0;
	}
	printable(c->ident, sizeof c->ident, identity, idlen);
	char req[4 + 2 * MAX_IDENTITY + 2];
	memcpy(req, "PSK ", 4);
	hexenc(req + 4, (const unsigned char *)identity, idlen);
	size_t reqlen = 4 + 2 * idlen;
	req[reqlen++] = '\n';

	char resp[3 + TICKET_LEN + 1 + 2 * MAX_PSK + 8];
	unsigned int ret = 0;
	/* when many cards connect, lookups wait for each other in the engine: this
	 * one may take what is left of the handshake's time */
	int n = keysvc(req, reqlen, resp, sizeof resp, c->deadline);
	if (n < 0) {
		logf_("peer=%s identity=%s handshake refused: key service unavailable", c->peer, c->ident);
		goto out;
	}
	if (strncmp(resp, "OK ", 3) != 0) {
		logf_("peer=%s identity=%s handshake refused: unknown identity", c->peer, c->ident);
		goto out;
	}
	const char *t = resp + 3, *sp = strchr(t, ' ');
	if (!sp || sp - t != TICKET_LEN)
		goto bad;
	const char *k = sp + 1;
	size_t klen = strcspn(k, "\r\n");
	if (klen == 0 || klen % 2 || klen / 2 > MAX_PSK || klen / 2 > max_psk_len)
		goto bad;
	for (size_t i = 0; i < klen / 2; i++) {
		int hi = hexval(k[2 * i]), lo = hexval(k[2 * i + 1]);
		if (hi < 0 || lo < 0) {
			OPENSSL_cleanse(psk, max_psk_len);
			goto bad;
		}
		psk[i] = (unsigned char)(hi << 4 | lo);
	}
	memcpy(c->ticket, t, TICKET_LEN);
	c->ticket[TICKET_LEN] = 0;
	c->known = 1;
	ret = (unsigned int)(klen / 2);
	goto out;
bad:
	logf_("peer=%s identity=%s handshake refused: malformed key service reply", c->peer, c->ident);
out:
	OPENSSL_cleanse(resp, sizeof resp);
	return ret;
}

/* Reason token for FAIL: lowercase, [a-z0-9_.:-], at most 64 bytes. */
static void reason_token(char *out, size_t outsz, unsigned long e)
{
	const char *r = e ? ERR_reason_error_string(e) : NULL;
	if (!r)
		r = "handshake_failed";
	size_t j = 0;
	for (size_t i = 0; r[i] && j + 1 < outsz && j < 64; i++) {
		char ch = r[i];
		if (ch >= 'A' && ch <= 'Z')
			ch = (char)(ch - 'A' + 'a');
		if (!((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == ':' || ch == '-'))
			ch = '_';
		out[j++] = ch;
	}
	out[j] = 0;
}

static int do_handshake(SSL *ssl, int fd, int64_t deadline)
{
	int fl = fcntl(fd, F_GETFL);
	fcntl(fd, F_SETFL, fl | O_NONBLOCK);
	int ok = 0;
	for (;;) {
		ERR_clear_error();
		int r = SSL_accept(ssl);
		if (r == 1) {
			ok = 1;
			break;
		}
		int e = SSL_get_error(ssl, r);
		if (e != SSL_ERROR_WANT_READ && e != SSL_ERROR_WANT_WRITE)
			break;
		int64_t left = deadline - now_ms();
		if (left <= 0) {
			errno = ETIMEDOUT;
			break;
		}
		struct pollfd p = {.fd = fd, .events = e == SSL_ERROR_WANT_READ ? POLLIN : POLLOUT};
		if (poll(&p, 1, (int)left) < 0 && errno != EINTR)
			break;
	}
	fcntl(fd, F_SETFL, fl);
	return ok;
}

static int mfl_bytes(SSL *ssl)
{
	switch (SSL_SESSION_get_max_fragment_length(SSL_get_session(ssl))) {
	case TLSEXT_max_fragment_length_512:
		return 512;
	case TLSEXT_max_fragment_length_1024:
		return 1024;
	case TLSEXT_max_fragment_length_2048:
		return 2048;
	case TLSEXT_max_fragment_length_4096:
		return 4096;
	}
	return 0;
}

/* How a relayed connection ended. */
enum relay_end {
	END_LOCAL,     /* idle timeout, admin.sock closed: send close_notify */
	END_CLEAN,     /* close_notify from the card: answer it */
	END_TRANSPORT, /* TCP close/reset, unexpected EOF: no more TLS I/O */
	END_TLS_FAIL,  /* fatal TLS error: report, no more TLS I/O */
};

/*
 * tls_end classifies an SSL_read/SSL_write failure. A close_notify is a clean
 * end. SSL_ERROR_SYSCALL and an unexpected EOF are the end of the transport,
 * which Amendment B 3.5 lets the card resume. Any other SSL_ERROR_SSL (bad
 * record MAC, decode error, a fatal alert from the peer) is a TLS failure;
 * the reason token goes to reason. After SYSCALL or SSL errors OpenSSL allows
 * no further I/O on the connection, SSL_shutdown included.
 */
static enum relay_end tls_end(SSL *ssl, int r, char *reason, size_t reasonsz)
{
	switch (SSL_get_error(ssl, r)) {
	case SSL_ERROR_ZERO_RETURN:
		return END_CLEAN;
	case SSL_ERROR_SSL: {
		unsigned long err = ERR_peek_last_error();
		if (ERR_GET_LIB(err) == ERR_LIB_SSL && ERR_GET_REASON(err) == SSL_R_UNEXPECTED_EOF_WHILE_READING)
			return END_TRANSPORT;
		reason_token(reason, reasonsz, err);
		return END_TLS_FAIL;
	}
	default:
		return END_TRANSPORT;
	}
}

/* relay copies between the card's TLS connection and admin.sock until one
 * side ends; it says how (reason set for END_TLS_FAIL). */
static enum relay_end relay(SSL *ssl, int tcp, int adm, char *reason, size_t reasonsz)
{
	unsigned char buf[16384];
	struct pollfd p[2] = {{.fd = tcp, .events = POLLIN}, {.fd = adm, .events = POLLIN}};
	for (;;) {
		int pending = SSL_pending(ssl) > 0;
		int r = poll(p, 2, pending ? 0 : cfg.idle_ms);
		if (r < 0) {
			if (errno == EINTR)
				continue;
			return END_LOCAL;
		}
		if (r == 0 && !pending) {
			logf_("idle timeout");
			return END_LOCAL;
		}
		if (pending || (p[0].revents & (POLLIN | POLLHUP | POLLERR))) {
			ERR_clear_error();
			int n = SSL_read(ssl, buf, sizeof buf);
			if (n <= 0) {
				if (SSL_get_error(ssl, n) == SSL_ERROR_WANT_READ)
					continue;
				return tls_end(ssl, n, reason, reasonsz);
			}
			if (write_all(adm, buf, (size_t)n) < 0)
				return END_LOCAL;
		}
		if (p[1].revents & (POLLIN | POLLHUP | POLLERR)) {
			ssize_t n = read(adm, buf, sizeof buf);
			if (n < 0 && errno == EINTR)
				continue;
			if (n <= 0)
				return END_LOCAL;
			for (ssize_t off = 0; off < n;) {
				ERR_clear_error();
				int w = SSL_write(ssl, buf + off, (int)(n - off));
				if (w <= 0)
					return tls_end(ssl, w, reason, reasonsz);
				off += w;
			}
		}
	}
}

static void *serve(void *arg)
{
	struct conn *c = arg;
	SSL *ssl = SSL_new(ctx);
	int adm = -1;
	if (!ssl || !SSL_set_ex_data(ssl, conn_idx, c) || !SSL_set_fd(ssl, c->fd))
		goto done;
	c->deadline = now_ms() + cfg.handshake_ms;
	if (!do_handshake(ssl, c->fd, c->deadline)) {
		unsigned long e = ERR_peek_last_error();
		char reason[80];
		reason_token(reason, sizeof reason, e);
		if (errno == ETIMEDOUT && !e)
			snprintf(reason, sizeof reason, "handshake_timeout");
		logf_("peer=%s identity=%s handshake failed: %s", c->peer, c->ident[0] ? c->ident : "-", reason);
		if (c->known) {
			char req[8 + TICKET_LEN + 80];
			int n = snprintf(req, sizeof req, "FAIL %s %s\n", c->ticket, reason);
			char resp[16];
			keysvc(req, (size_t)n, resp, sizeof resp, now_ms() + 3000);
		}
		goto done;
	}
	const char *cipher = SSL_get_cipher_name(ssl);
	int mfl = mfl_bytes(ssl);
	logf_("peer=%s identity=%s handshake ok: %s %s mfl=%d", c->peer, c->ident, SSL_get_version(ssl), cipher, mfl);
	adm = unix_connect(cfg.admin_sock, 5000);
	if (adm < 0) {
		logf_("peer=%s admin socket unavailable: %s", c->peer, strerror(errno));
		goto done;
	}
	char hdr[256];
	int hl = snprintf(hdr, sizeof hdr, "SCP81/1 %s %s %s %s %d\r\n", c->ticket, cipher, SSL_get_version(ssl), c->peer, mfl);
	if (hl <= 0 || (size_t)hl >= sizeof hdr || write_all(adm, hdr, (size_t)hl) < 0)
		goto done;
	set_timeouts(adm, cfg.idle_ms);
	set_timeouts(c->fd, cfg.idle_ms);
	char why[80];
	switch (relay(ssl, c->fd, adm, why, sizeof why)) {
	case END_TLS_FAIL: {
		/* Tell the engine before closing admin.sock, so the session ends
		 * instead of waiting for a resume (Amendment B 3.3.1, 3.3.4). */
		logf_("peer=%s identity=%s TLS failure: %s", c->peer, c->ident, why);
		char req[8 + TICKET_LEN + 80];
		int n = snprintf(req, sizeof req, "END %s %s\n", c->ticket, why);
		char resp[16];
		if (n <= 0 || (size_t)n >= sizeof req || keysvc(req, (size_t)n, resp, sizeof resp, now_ms() + 3000) < 0 || strncmp(resp, "OK", 2) != 0)
			logf_("peer=%s identity=%s TLS failure NOT reported to the engine: the session waits for a resume", c->peer, c->ident);
		break;
	}
	case END_TRANSPORT:
		logf_("peer=%s identity=%s connection lost", c->peer, c->ident);
		break;
	case END_CLEAN:
	case END_LOCAL:
		SSL_shutdown(ssl);
		logf_("peer=%s identity=%s closed", c->peer, c->ident);
		break;
	}
done:
	OPENSSL_cleanse(c->ticket, sizeof c->ticket);
	if (adm >= 0)
		close(adm);
	SSL_free(ssl);
	close(c->fd);
	free(c);
	sem_post(&free_conns);
	ERR_clear_error();
	return NULL;
}

static int listen_on(const char *hostport)
{
	char host[256];
	const char *colon = strrchr(hostport, ':');
	if (!colon || (size_t)(colon - hostport) >= sizeof host)
		return -1;
	memcpy(host, hostport, (size_t)(colon - hostport));
	host[colon - hostport] = 0;
	char *h = host;
	if (h[0] == '[') {
		h++;
		h[strcspn(h, "]")] = 0;
	}
	struct addrinfo hints = {.ai_socktype = SOCK_STREAM, .ai_flags = AI_PASSIVE | AI_NUMERICHOST}, *ai;
	if (getaddrinfo(h[0] ? h : NULL, colon + 1, &hints, &ai) != 0)
		return -1;
	int fd = socket(ai->ai_family, SOCK_STREAM | SOCK_CLOEXEC, 0);
	int one = 1;
	if (fd >= 0) {
		setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one);
		if (bind(fd, ai->ai_addr, ai->ai_addrlen) < 0 || listen(fd, SOMAXCONN) < 0) {
			close(fd);
			fd = -1;
		}
	}
	freeaddrinfo(ai);
	return fd;
}

/* --check: the engine answers on key.sock, here for an identity no card has. */
static int check(void)
{
	char resp[8];
	static const char req[] = "PSK 6865616c74682d636865636b\n"; /* health-check */
	if (keysvc(req, sizeof req - 1, resp, sizeof resp, now_ms() + cfg.handshake_ms) > 0 && strncmp(resp, "NO", 2) == 0)
		return 0;
	fprintf(stderr, "scp81-tlsd: the engine does not answer on %s\n", cfg.key_sock);
	return 1;
}

static void usage(void)
{
	fprintf(stderr,
		"usage: scp81-tlsd --socket-dir DIR [--listen HOST:PORT] [--max-conns N]\n"
		"                  [--handshake-timeout SEC] [--idle-timeout SEC] [--allow-null]\n"
		"       scp81-tlsd --socket-dir DIR --check\n"
		"  --socket-dir         the engine's SCP81_SOCKET_DIR (key.sock, admin.sock)\n"
		"  --listen             TCP address cards connect to (default 127.0.0.1:8443)\n"
		"  --max-conns          connections at a time, default 1024; the next ones wait to be\n"
		"                       accepted\n"
		"  --check              only ask the engine for a key, exit 0 if it answers\n"
		"  --allow-null         also offer PSK-NULL-SHA256 (lab only: no encryption)\n");
	exit(2);
}

int main(int argc, char **argv)
{
	static const struct option opts[] = {
		{"listen", required_argument, 0, 'l'},
		{"socket-dir", required_argument, 0, 's'},
		{"max-conns", required_argument, 0, 'm'},
		{"handshake-timeout", required_argument, 0, 'h'},
		{"idle-timeout", required_argument, 0, 'i'},
		{"allow-null", no_argument, 0, 'n'},
		{"check", no_argument, 0, 'c'},
		{0, 0, 0, 0},
	};
	const char *dir = NULL;
	int o, only_check = 0;
	while ((o = getopt_long(argc, argv, "", opts, NULL)) != -1) {
		switch (o) {
		case 'l':
			cfg.listen = optarg;
			break;
		case 's':
			dir = optarg;
			break;
		case 'm':
			cfg.max_conns = atoi(optarg);
			break;
		case 'h':
			cfg.handshake_ms = atoi(optarg) * 1000;
			break;
		case 'i':
			cfg.idle_ms = atoi(optarg) * 1000;
			break;
		case 'n':
			cfg.allow_null = 1;
			break;
		case 'c':
			only_check = 1;
			break;
		default:
			usage();
		}
	}
	if (!dir || cfg.max_conns <= 0 || cfg.handshake_ms <= 0 || cfg.idle_ms <= 0)
		usage();
	if ((size_t)snprintf(cfg.key_sock, sizeof cfg.key_sock, "%s/key.sock", dir) >= sizeof cfg.key_sock ||
	    (size_t)snprintf(cfg.admin_sock, sizeof cfg.admin_sock, "%s/admin.sock", dir) >= sizeof cfg.admin_sock) {
		fprintf(stderr, "scp81-tlsd: socket directory path too long\n");
		return 2;
	}
	signal(SIGPIPE, SIG_IGN);
	if (only_check)
		return check();
	/* a connection has at most three descriptors: the card's socket, the
	 * admin server, and the key service */
	struct rlimit rl;
	rlim_t need = 3 * (rlim_t)cfg.max_conns + 32;
	if (getrlimit(RLIMIT_NOFILE, &rl) < 0 || (rl.rlim_cur < need && (rl.rlim_cur = need, setrlimit(RLIMIT_NOFILE, &rl) < 0))) {
		fprintf(stderr, "scp81-tlsd: %d connections need a limit of %llu open files: %s\n", cfg.max_conns,
			(unsigned long long)need, strerror(errno));
		return 1;
	}

	ctx = SSL_CTX_new(TLS_server_method());
	if (!ctx)
		return 1;
	SSL_CTX_set_min_proto_version(ctx, TLS1_2_VERSION);
	SSL_CTX_set_max_proto_version(ctx, TLS1_2_VERSION);
	SSL_CTX_set_options(ctx, SSL_OP_NO_TICKET | SSL_OP_NO_RENEGOTIATION | SSL_OP_NO_COMPRESSION |
				     SSL_OP_CIPHER_SERVER_PREFERENCE);
	SSL_CTX_set_session_cache_mode(ctx, SSL_SESS_CACHE_OFF);
	const char *ciphers = cfg.allow_null ? "PSK-AES128-GCM-SHA256:PSK-AES128-CBC-SHA256:PSK-NULL-SHA256:@SECLEVEL=0"
					     : "PSK-AES128-GCM-SHA256:PSK-AES128-CBC-SHA256";
	if (!SSL_CTX_set_cipher_list(ctx, ciphers)) {
		ERR_print_errors_fp(stderr);
		return 1;
	}
	SSL_CTX_set_psk_server_callback(ctx, psk_cb);
	conn_idx = SSL_get_ex_new_index(0, NULL, NULL, NULL, NULL);

	int lfd = listen_on(cfg.listen);
	if (lfd < 0) {
		fprintf(stderr, "scp81-tlsd: cannot listen on %s: %s\n", cfg.listen, strerror(errno));
		return 1;
	}
	logf_("listening on %s, TLS 1.2 PSK (%s), max %d connections", cfg.listen, ciphers, cfg.max_conns);

	pthread_attr_t attr;
	pthread_attr_init(&attr);
	pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
	sem_init(&free_conns, 0, (unsigned)cfg.max_conns);
	for (;;) {
		/* Above max_conns cards wait in the kernel's accept queue: many at
		 * once take longer, none is turned away. */
		if (sem_trywait(&free_conns) < 0) {
			logf_("all %d connections are in use, the next ones wait", cfg.max_conns);
			while (sem_wait(&free_conns) < 0)
				; /* EINTR */
		}
		struct sockaddr_storage ss;
		socklen_t sl = sizeof ss;
		int fd = accept4(lfd, (struct sockaddr *)&ss, &sl, SOCK_CLOEXEC);
		if (fd < 0) {
			if (errno == EINTR || errno == ECONNABORTED || errno == EMFILE || errno == ENFILE) {
				sem_post(&free_conns);
				continue;
			}
			fprintf(stderr, "scp81-tlsd: accept: %s\n", strerror(errno));
			return 1;
		}
		char addr[INET6_ADDRSTRLEN] = "?";
		int port = 0;
		if (ss.ss_family == AF_INET) {
			struct sockaddr_in *a = (struct sockaddr_in *)&ss;
			inet_ntop(AF_INET, &a->sin_addr, addr, sizeof addr);
			port = ntohs(a->sin_port);
		} else if (ss.ss_family == AF_INET6) {
			struct sockaddr_in6 *a = (struct sockaddr_in6 *)&ss;
			inet_ntop(AF_INET6, &a->sin6_addr, addr, sizeof addr);
			port = ntohs(a->sin6_port);
		}
		struct conn *c = calloc(1, sizeof *c);
		if (!c) {
			sem_post(&free_conns);
			close(fd);
			continue;
		}
		c->fd = fd;
		if (ss.ss_family == AF_INET6)
			snprintf(c->peer, sizeof c->peer, "[%s]:%d", addr, port);
		else
			snprintf(c->peer, sizeof c->peer, "%s:%d", addr, port);
		int one = 1;
		setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one);
		pthread_t th;
		if (pthread_create(&th, &attr, serve, c) != 0) {
			sem_post(&free_conns);
			close(fd);
			free(c);
		}
	}
}
