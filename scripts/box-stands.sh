#!/bin/sh
# Test stands on one box behind one public domain: test OIDC issuer, saas-ru and saas-eu control planes, a
# private-browser server, the edge and an ngrok tunnel. Provider keys are mapped from the box environment
# (CLOUDRU_API_KEY, YANDEX_AI_API_KEY, OPENROUTER_API_KEY, XAI_API_KEY) inside this script; nothing is printed.
# Layout: $S/{ru,eu,private}/edition.json (copies of examples/ with the public domain), binaries in $B.
set -eu
S=${STANDS_DIR:?folder of the stands}
B=${STANDS_BIN:?folder with control-plane, testissuer, factory-server, vibechat-server}
D=${STANDS_DOMAIN:?the public domain (ngrok static domain)}
PI_DIR=${STANDS_PI_DIR:?the pinned Pi install}
start() { name=$1; shift; setsid nohup "$@" >"$S/$name.log" 2>&1 </dev/null & echo $! >"$S/$name.pid"; }
running() { [ -f "$S/$1.pid" ] && kill -0 "$(cat "$S/$1.pid")" 2>/dev/null; }

running issuer || start issuer $B/testissuer -listen 127.0.0.1:8099 -issuer https://$D/__issuer

if ! running ru; then
  ( export CP_EDITION=$S/ru/edition.json CP_DATA=$S/ru/data CP_HTTP=127.0.0.1:8091 CP_PUBLIC_URL=https://$D \
      CP_DRIVER=process CP_SERVER_BIN=$B/factory-server CP_PI_DIR=$PI_DIR CP_PI_NODE=/usr/local/bin/node CP_SLUG_PREFIX=ru
    export VIBECHAT_CLOUDRU_KEY="${CLOUDRU_API_KEY:-}" VIBECHAT_YANDEX_KEY="${YANDEX_AI_API_KEY:-}"
    start ru $B/control-plane serve )
fi
if ! running eu; then
  ( export CP_EDITION=$S/eu/edition.json CP_DATA=$S/eu/data CP_HTTP=127.0.0.1:8092 CP_PUBLIC_URL=https://$D \
      CP_DRIVER=process CP_SERVER_BIN=$B/factory-server CP_PI_DIR=$PI_DIR CP_PI_NODE=/usr/local/bin/node CP_SLUG_PREFIX=eu
    export VIBECHAT_OPENROUTER_KEY="${OPENROUTER_API_KEY:-}" VIBECHAT_XAI_KEY="${XAI_API_KEY:-}"
    start eu $B/control-plane serve )
fi
if ! running private; then
  export VIBECHAT_DATA_DIR=$S/private/data
  if [ ! -f $S/private/host-token ]; then
    umask 077; $B/vibechat-server token new 2>/dev/null | head -1 > $S/private/host-token
  fi
  ( export VIBECHAT_PI_DIR=$PI_DIR VIBECHAT_PI_NODE=/usr/local/bin/node VIBECHAT_OPENROUTER_KEY="${OPENROUTER_API_KEY:-}" VIBECHAT_XAI_KEY="${XAI_API_KEY:-}" HOME=$S/private/home
    mkdir -p $S/private/home
    start private $B/vibechat-server serve --listen 127.0.0.1:8093 --preview-listen 127.0.0.1:8094 --allowed-host $D --browser-login )
fi
running edge || start edge $B/control-plane edge --listen 127.0.0.1:8080 \
  --stand "ru=SaaS RU (pocketbase sign-up, YooKassa test, GigaChat-4)@127.0.0.1:8091/_cp/" \
  --stand "eu=SaaS EU (OIDC sign-in, Robokassa test, OpenRouter + xAI)@127.0.0.1:8092/_cp/" \
  --stand "private=Private browser (one user, host token sign-in, OpenRouter)@127.0.0.1:8093/" \
  --mount /__issuer=127.0.0.1:8099
running ngrok || start ngrok ngrok http 127.0.0.1:8080 --url=https://$D --log stdout --config "$HOME/.config/ngrok/ngrok.yml,$S/ngrok-extra.yml"
echo started
