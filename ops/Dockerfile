# Compose image for the omni stack: one image, every binary.
#
# This is the self-hosting / evaluation image used by ops/docker-compose.yml.
# The appliance (RPM + systemd) never uses it. See ops/README.md (operator
# page) and "The appliance model" in docs/kb/deployment.md.
#
# Model: one process per unit is one process per container. The image carries
# the server plus every plugin binary; ops/docker-compose.yml is the roster —
# one service per packaging/plugins.d/<name>.json drop-in. There is no
# converger and no dnf path inside the stack: adding a plugin is adding a
# service. Restart/Kill on the plugins page sends the process SIGTERM via a
# `shutdown` frame; the process exits non-zero and Compose restarts it.
#
# UID table — the single place user names and uids meet. 10000 is the
# server; plugin uids are assigned in the order plugins were added and never reused. The final stage
# bakes these into /etc/passwd + /etc/group so the server's peer-checked
# bootstrap socket (cmd/omni/bootstrapsock_linux.go: peerOSUser resolves the
# kernel-reported uid by name through /etc/passwd, checked by
# bootstrapNameAllowed) maps each plugin container's `user:` back to its
# plugin user. ops/docker-compose.yml `user:` values MUST match this table.
#
#   omni-app         10000
#   omni-accounting  10001
#   omni-auth        10002
#   omni-comms       10003
#   (10004 unused)
#   omni-git         10005
#   omni-relay       10006
#   omni-search      10007
#   omni-wiki        10008
#   omni-chat        10009
#   (10010 reserved: sheets)
#   omni-warehouse   10011
#
# The chat plugin's speech model files and the search model are NOT baked:
# they mount as volumes (see ops/README.md). Only the ONNX Runtime shared
# library the search and chat plugins need at runtime (the same .so the RPM
# specs install under /usr/lib/omni-search and /usr/lib/omni-chat) is
# carried, at the same paths.

# --- build -----------------------------------------------------------------
FROM docker.io/library/golang:1.27 AS build

# cgo (search, chat) needs a C toolchain; curl/tar fetch the ONNX Runtime .so.
RUN apt-get update && apt-get install -y --no-install-recommends \
        gcc libc6-dev curl ca-certificates tar \
    && rm -rf /var/lib/apt/lists

WORKDIR /src
COPY . /src

# ONNX Runtime shared library, same version + path the RPM spec ships
# (packaging/omni-search-plugin.spec Source3; must match the
# yalue/onnxruntime_go binding in plugins/search/go.mod). Downloaded, not
# vendored — nothing in git carries a binary .so.
ARG ORT_VER=1.26.0
RUN mkdir -p /out/ort \
 && curl -fsSL "https://github.com/microsoft/onnxruntime/releases/download/v${ORT_VER}/onnxruntime-linux-x64-${ORT_VER}.tgz" \
      | tar -xz --strip-components=2 -C /out/ort "onnxruntime-linux-x64-${ORT_VER}/lib/libonnxruntime.so.${ORT_VER}"

# Server: the root module.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni ./cmd/omni

# Plugins: each plugin is its own Go module (with a replace back to the
# repo root), so each builds inside its own directory, the way
# build-rpm.sh / the specs' %build sections do (cd plugins/<name>).
# CGO stays off for everything but search and chat (whose transcribe
# handler links ONNX Runtime).
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-accounting-plugin ./plugins/accounting
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-auth-plugin ./plugins/auth
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-comms-plugin ./plugins/comms
RUN cd /src/plugins/chat && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-chat-plugin .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-git-plugin ./plugins/git
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-relay-plugin ./plugins/relay
RUN cd /src/plugins/search && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-search-plugin .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-wiki-plugin ./plugins/wiki
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/omni-warehouse-plugin ./plugins/warehouse

# --- runtime ----------------------------------------------------------------
FROM rockylinux:9-minimal

# git plugin needs git; ssh remotes need a client; every outbound fetch
# needs CA roots.
RUN microdnf install -y --setopt=install_weak_deps=False \
        ca-certificates git openssh-clients \
 && microdnf clean all \
 && rm -rf /var/cache/dnf

COPY --from=build /out/omni /usr/bin/omni
COPY --from=build /out/omni-accounting-plugin /usr/bin/omni-accounting-plugin
COPY --from=build /out/omni-auth-plugin /usr/bin/omni-auth-plugin
COPY --from=build /out/omni-comms-plugin /usr/bin/omni-comms-plugin
COPY --from=build /out/omni-chat-plugin /usr/bin/omni-chat-plugin
COPY --from=build /out/omni-git-plugin /usr/bin/omni-git-plugin
COPY --from=build /out/omni-relay-plugin /usr/bin/omni-relay-plugin
COPY --from=build /out/omni-search-plugin /usr/bin/omni-search-plugin
COPY --from=build /out/omni-wiki-plugin /usr/bin/omni-wiki-plugin
COPY --from=build /out/omni-warehouse-plugin /usr/bin/omni-warehouse-plugin

# ONNX Runtime library at the RPM path so ORT_LIB_PATH-style lookups keep
# working (see configs/search-plugin.ini).
COPY --from=build /out/ort/libonnxruntime.so.1.26.0 /usr/lib/omni-search/libonnxruntime.so.1.26.0
RUN ln -sf libonnxruntime.so.1.26.0 /usr/lib/omni-search/libonnxruntime.so
COPY --from=build /out/ort/libonnxruntime.so.1.26.0 /usr/lib/omni-chat/libonnxruntime.so.1.26.0
RUN ln -sf libonnxruntime.so.1.26.0 /usr/lib/omni-chat/libonnxruntime.so

# Schema seed (*.dsl) and the plugin roster drop-ins, at the RPM paths.
COPY schema/*.dsl /usr/share/omni/schema/
COPY packaging/plugins.d/*.json /usr/share/omni/plugins.d/

# Shipped non-sensitive config, at the RPM path (/etc/omni).
COPY configs/omni.ini /etc/omni/omni.ini
COPY configs/backup.ini /etc/omni/backup.ini
COPY configs/accounting-plugin.ini /etc/omni/accounting-plugin.ini
COPY configs/auth-plugin.ini /etc/omni/auth-plugin.ini
COPY configs/comms-plugin.ini /etc/omni/comms-plugin.ini
COPY configs/chat-plugin.ini /etc/omni/chat-plugin.ini
COPY configs/git-plugin.ini /etc/omni/git-plugin.ini
COPY configs/relay-plugin.ini /etc/omni/relay-plugin.ini
COPY configs/search-plugin.ini /etc/omni/search-plugin.ini
COPY configs/wiki-plugin.ini /etc/omni/wiki-plugin.ini
COPY configs/warehouse-plugin.ini /etc/omni/warehouse-plugin.ini
COPY configs/warehouse-datasets.json /etc/omni/warehouse-datasets.json

# Compose networking: containers are their own network namespace, so the
# shipped peer-socket DSNs (postgres:///…?host=/var/run/postgresql) and
# loopback endpoints (http://localhost:8080/query) cannot work here. Point
# the baked inis at the compose services instead. Secrets still arrive via
# the environment (ops/omni.env, gitignored); PGPASSWORD applies to a DSN
# that omits the password, but the compose DSNs below carry the stock postgres
# password directly, as this image never leaves the self-hosting stack.
RUN sed -i 's|postgres:///omni?host=/var/run/postgresql&user=omni-app|postgres://postgres:postgres@postgres:5432/omni?sslmode=disable|' /etc/omni/omni.ini \
 && sed -i 's|postgres:///omni_relay?host=/var/run/postgresql&user=omni-relay|postgres://postgres:postgres@postgres:5432/omni_relay?sslmode=disable|' /etc/omni/relay-plugin.ini \
 && sed -i 's|postgres:///omni_search?host=/var/run/postgresql&user=omni-search|postgres://postgres:postgres@postgres:5432/omni_search?sslmode=disable|' /etc/omni/search-plugin.ini \
 && sed -i 's|http://localhost:8080/query|http://omni:8080/query|g' /etc/omni/*.ini

# Service users from the UID table above, so peerOSUser resolves every
# container's kernel uid to its plugin user through /etc/passwd.
RUN groupadd -g 10000 omni-app \
 && groupadd -g 10001 omni-accounting \
 && groupadd -g 10002 omni-auth \
 && groupadd -g 10003 omni-comms \
 && groupadd -g 10005 omni-git \
 && groupadd -g 10006 omni-relay \
 && groupadd -g 10007 omni-search \
 && groupadd -g 10008 omni-wiki \
 && groupadd -g 10009 omni-chat \
 && groupadd -g 10011 omni-warehouse \
 && useradd -u 10000 -g 10000 -d /var/lib/omni -s /sbin/nologin omni-app \
 && useradd -u 10001 -g 10001 -d /var/lib/omni-accounting -s /sbin/nologin omni-accounting \
 && useradd -u 10002 -g 10002 -d /var/lib/omni-auth -s /sbin/nologin omni-auth \
 && useradd -u 10003 -g 10003 -d /var/lib/omni-comms -s /sbin/nologin omni-comms \
 && useradd -u 10005 -g 10005 -d /var/cache/omni-git -s /sbin/nologin omni-git \
 && useradd -u 10006 -g 10006 -d /var/lib/omni-relay -s /sbin/nologin omni-relay \
 && useradd -u 10007 -g 10007 -d /var/lib/omni-search -s /sbin/nologin omni-search \
 && useradd -u 10008 -g 10008 -d /var/lib/omni-wiki -s /sbin/nologin omni-wiki \
 && useradd -u 10009 -g 10009 -d /var/lib/omni-chat -s /sbin/nologin omni-chat \
 && useradd -u 10011 -g 10011 -d /var/lib/omni-warehouse -s /sbin/nologin omni-warehouse \
 && mkdir -p /run/omni /var/lib/omni

EXPOSE 8080

CMD ["/usr/bin/omni"]
