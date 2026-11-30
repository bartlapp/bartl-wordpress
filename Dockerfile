# SPDX-License-Identifier: Apache-2.0
FROM docker.io/library/golang:1.25.4-bookworm AS builder
WORKDIR /src
COPY go.* ./
RUN go mod download
COPY cmd ./cmd
COPY api ./api
COPY internal ./internal
RUN --mount=type=cache,id=bartl-wordpress-go-build,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/controller ./cmd/controller \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/wordpress-worker ./cmd/worker
RUN mkdir -p /out/licenses \
 && find /go/pkg/mod -type f \( -iname 'LICENSE*' -o -iname 'NOTICE*' -o -iname 'COPYING*' \) -exec cp --parents '{}' /out/licenses/ \;

FROM docker.io/library/debian:trixie-slim
ARG TARGETARCH=amd64
# Release artifacts are pinned by SHA256. WordPress SHA1 values published by
# wordpress.org and the wp-cli SHA512 were cross-checked when pinning.
ARG WORDPRESS_708_SHA256=4d3aed6d17dd772aba8a272226e611627ce65b530c808db5b66bd295a54ddb29
ARG WORDPRESS_714_SHA256=881e53a4681ff2cd911651b11cccdede5ae477ddf0765af5d6a1a8b219a1d835
ARG OIDC_PLUGIN_SHA256=81c009fe8f8f1504b329656d5a41176b5de09febfca4574393889c46387f8a97
ARG WPCLI_SHA256=ce34ddd838f7351d6759068d09793f26755463b4a4610a5a5c0a97b68220d85c
ARG RESTIC_SHA256=f415415624dcc452f2a02b8c33641791a8c6d6d3b65bbb3543fcf9a25151585c
RUN test "$TARGETARCH" = amd64 \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl bzip2 unzip \
      apache2 libapache2-mod-php8.4 php8.4-cli php8.4-mysql php8.4-curl php8.4-xml php8.4-mbstring \
      php8.4-gd php8.4-intl php8.4-zip mariadb-server mariadb-client \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 1000 wordpress \
 && useradd --uid 1000 --gid 1000 --home-dir /run/bartl --no-create-home --shell /usr/sbin/nologin wordpress \
 && mkdir -p /usr/local/lib/wordpress /usr/local/share/wordpress/content/plugins /usr/local/share/wordpress/content/themes /usr/local/lib/wp-cli /tmp/dl \
 && cd /tmp/dl \
 && for pair in "7.0.8:$WORDPRESS_708_SHA256" "7.1.4:$WORDPRESS_714_SHA256"; do \
      v="${pair%%:*}"; sum="${pair#*:}"; \
      curl -fsSL --retry 3 "https://wordpress.org/wordpress-$v.tar.gz" -o "wp-$v.tar.gz" \
      && echo "$sum  wp-$v.tar.gz" | sha256sum -c - \
      && mkdir "/usr/local/lib/wordpress/$v" \
      && tar -xzf "wp-$v.tar.gz" -C "/usr/local/lib/wordpress/$v" --strip-components=1 \
      && printf "<?php\nrequire '/run/bartl/wp-config.php';\nrequire_once ABSPATH . 'wp-settings.php';\n" > "/usr/local/lib/wordpress/$v/wp-config.php" \
      || exit 1; \
    done \
 && cp -a /usr/local/lib/wordpress/7.1.4/wp-content/themes/twentytwentyfive /usr/local/share/wordpress/content/themes/ \
 && rm -rf /usr/local/lib/wordpress/*/wp-content \
 && curl -fsSL --retry 3 https://downloads.wordpress.org/plugin/daggerhart-openid-connect-generic.3.11.3.zip -o oidc.zip \
 && echo "$OIDC_PLUGIN_SHA256  oidc.zip" | sha256sum -c - \
 && unzip -q oidc.zip -d /usr/local/share/wordpress/content/plugins \
 && curl -fsSL --retry 3 https://github.com/wp-cli/wp-cli/releases/download/v2.12.0/wp-cli-2.12.0.phar -o /usr/local/lib/wp-cli/wp-cli.phar \
 && echo "$WPCLI_SHA256  /usr/local/lib/wp-cli/wp-cli.phar" | sha256sum -c - \
 && curl -fsSL --retry 3 https://github.com/restic/restic/releases/download/v0.19.1/restic_0.19.1_linux_amd64.bz2 -o restic.bz2 \
 && echo "$RESTIC_SHA256  restic.bz2" | sha256sum -c - \
 && bzip2 -dc restic.bz2 > /usr/local/bin/restic \
 && chmod 0755 /usr/local/bin/restic \
 && ln -s /data/uploads /usr/local/share/wordpress/content/uploads \
 && mkdir -p /usr/local/share/licenses/wordpress /usr/local/share/licenses/restic \
 && cp /usr/local/lib/wordpress/7.1.4/license.txt /usr/local/share/licenses/wordpress/ \
 && curl -fsSL --retry 3 https://raw.githubusercontent.com/restic/restic/v0.19.1/LICENSE -o /usr/local/share/licenses/restic/LICENSE \
 && cd / && rm -rf /tmp/dl \
 && mkdir -p /data /staging /run/bartl /configuration /bootstrap \
 && chown 1000:1000 /data /staging /run/bartl
COPY --from=builder /out/controller /out/wordpress-worker /usr/local/bin/
COPY --from=builder /out/licenses/ /usr/local/share/licenses/go-modules/
COPY LICENSE NOTICE /usr/local/share/licenses/bartl-wordpress/
ARG SOURCE_REVISION
ARG SOURCE_SHA256
LABEL org.opencontainers.image.title="bartl-wordpress" \
      org.opencontainers.image.revision="$SOURCE_REVISION" \
      sh.bartl.source.archive.sha256="$SOURCE_SHA256" \
      org.opencontainers.image.licenses="Apache-2.0 AND GPL-2.0-or-later"
USER 1000:1000
WORKDIR /run/bartl
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/wordpress-worker"]
CMD ["serve"]
