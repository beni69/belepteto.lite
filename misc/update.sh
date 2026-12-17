#!/bin/sh
# Download the latest CI build of belepteto from nightly.link into the
# repository root and restart the systemd user service.
set -eu

BRANCH="${BRANCH:-main}"

cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

# Turn the origin remote (https://github.com/owner/repo(.git) or
# git@github.com:owner/repo(.git)) into "owner/repo".
REPO="$(git remote get-url origin | sed -E 's#^.*github\.com[:/]##; s#\.git$##; s#/$##')"

case "$(uname -m)" in
    x86_64 | amd64) ARCH=amd64 ;;
    aarch64 | arm64) ARCH=arm64 ;;
    *)
        echo "unsupported architecture: $(uname -m)" >&2
        exit 1
        ;;
esac

ARTIFACT="belepteto-linux-$ARCH"
URL="https://nightly.link/$REPO/workflows/ci/$BRANCH/$ARTIFACT.zip"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

wget -O "$TMP/$ARTIFACT.zip" "$URL"
unzip -o "$TMP/$ARTIFACT.zip" -d "$TMP"
chmod +x "$TMP/$ARTIFACT"
mv -f "$TMP/$ARTIFACT" ./belepteto

systemctl --user restart belepteto.service
