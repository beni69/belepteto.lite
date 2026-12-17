#!/bin/sh
# Install belepteto as a systemd user service running from this checkout.
# The service expects the checkout to live at ~/belepteto.
set -eu

missing=0
for cmd in git wget unzip systemctl; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "$cmd is not found" >&2
        missing=1
    fi
done
if [ "$missing" -ne 0 ]; then
    echo "Install the dependencies listed above to use ${0##*/}" >&2
    exit 1
fi

cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

if [ "$(pwd -P)" != "$(cd "$HOME/belepteto" 2>/dev/null && pwd -P)" ]; then
    echo "this checkout is at $(pwd -P), but misc/belepteto.service expects ~/belepteto" >&2
    echo "clone the repository to ~/belepteto or edit the paths in the service file" >&2
    exit 1
fi

chmod +x misc/update.sh
touch .env

mkdir -vp ~/.config/systemd/user/
ln -sfv "$PWD/misc/belepteto.service" ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable belepteto.service

# Downloads the binary and (re)starts the service.
misc/update.sh

systemctl --user status belepteto.service
