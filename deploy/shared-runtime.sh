#!/bin/bash
# Run on the Linux host. Never starts, stops or restarts a game.
set -euo pipefail
umask 027
base=/pylon
servers=$base/servers
store=$base/tModLoader
die() { echo "$*" >&2; exit 1; }
version_ok() { [[ $1 =~ ^v[0-9]+(\.[0-9]+){2,3}$ ]] || die "Invalid tModLoader version: $1"; }

# Publish once from a trusted, unpacked Linux build. Never modify a mounted version.
stage() {
    local src=$1 version file
    version=$(tr -d '\r' < "$src/.ver")
    version_ok "$version"
    [[ ! -L $store && ! -e $store/$version && ! -L $store/$version ]] || die "Unsafe store or existing $version"
    install -d -o root -g pylon-worlds -m 0750 "$store"
    tmp=$(mktemp -d "$store/.stage-XXXXXXXX")
    trap 'rm -rf -- "$tmp"' EXIT
    cp -R -- "$src"/{.ver,Content,Libraries,dotnet,tModLoader.dll,tModLoader.deps.json,tModLoader.runtimeconfig.json} "$tmp/"
    for file in LaunchUtils DedicatedServerUtils tModLoader.pdb tModLoader.xml tModLoader.runtimeconfig.dev.json tMLMod.targets; do
        if [[ -e $src/$file ]]; then cp -R -- "$src/$file" "$tmp/"; fi
    done
    local special
    special=$(find "$tmp" ! -type d ! -type f -print -quit)
    [[ -z $special ]] || die "Unpack links as real files before staging"
    [[ -x $tmp/dotnet/dotnet && -s $tmp/tModLoader.dll && -d $tmp/Content && -d $tmp/Libraries/Native/Linux ]] ||
        die "Incomplete Linux runtime"
    local native=$tmp/Libraries/Native/Linux
    if [[ ! -f $native/libSDL2.so ]]; then cp "$native/libSDL2-2.0.so.0" "$native/libSDL2.so"; fi
    # Mount points only. No account data or logs go in the shared build.
    mkdir "$tmp/tModLoader-Logs"
    touch "$tmp/steam_appid.txt" "$tmp/banlist.txt"
    chown -R root:pylon-worlds "$tmp"
    chmod -R u=rwX,g=rX,o= "$tmp"
    mv -T -- "$tmp" "$store/$version"
    trap - EXIT
    echo "Staged $store/$version"
}

prepare() {
    local id=$1 slot=$servers/$1 file source
    [[ $id =~ ^(adventure-[1-4]|arenas-[12]|duels-[12])$ ]] || die "Unknown server: $id"
    local unit=pylon-game@$id.service
    local drop=/etc/systemd/system/$unit.d/50-shared-runtime.conf
    [[ $(systemctl show -p LoadState --value "$unit") == loaded ]] || die "Missing unit: $unit"
    [[ $(systemctl show -p ActiveState --value "$unit") == inactive ]] || die "Stop $id before assigning a runtime"
    [[ -d $slot/server && -d $slot/save/Worlds && ! -L $slot && ! -L $slot/server ]] || die "Missing or redirected server: $slot"
    [[ ! -L $slot/logs ]] || die "Redirected logs for $id"
    install -d -o pylon -g pylon-worlds -m 0700 "$slot/logs"
    for file in steam_appid.txt banlist.txt; do
        [[ ! -L $slot/$file && ! -L $slot/server/$file ]] || die "Redirected $file"
        if [[ ! -e $drop ]]; then
            source=$slot/server/$file
            if [[ $file == banlist.txt && ! -e $source ]]; then source=/dev/null; fi
            [[ -f $source || $source == /dev/null ]] || die "Missing or invalid $file for $id"
            if [[ -e $slot/$file ]]; then
                [[ -f $slot/$file ]] && cmp -s "$source" "$slot/$file" || die "Reconcile $file for $id before migration"
            else
                install -o pylon -g pylon-worlds -m 0600 "$source" "$slot/$file"
            fi
        fi
        [[ -f $slot/$file && $(stat -c '%U:%a:%h' "$slot/$file") == pylon:600:1 ]] ||
            die "Expected private $slot/$file owned by pylon with mode 0600 and one link"
    done
}

assign() {
    local version=$1 id=$2 unit=pylon-game@$2.service.d
    local saved=$base/systemd/$unit drop=/etc/systemd/system/$unit file=50-shared-runtime.conf
    # Keep the assignment with the data so /pylon/install.sh can restore it.
    [[ ! -L $base/systemd && ! -L $saved && ! -L $drop && ! -L $saved/$file && ! -L $drop/$file ]] ||
        die "Redirected runtime settings for $id"
    mkdir -p "$saved" "$drop"
    local tmpfile
    tmpfile=$(mktemp "$saved/.runtime-XXXXXXXX")
    cat > "$tmpfile" <<EOF
[Service]
BindReadOnlyPaths=$store/$version:$servers/%i/server
BindPaths=$servers/%i/logs:$servers/%i/server/tModLoader-Logs
BindPaths=$servers/%i/steam_appid.txt:$servers/%i/server/steam_appid.txt
BindPaths=$servers/%i/banlist.txt:$servers/%i/server/banlist.txt
EOF
    chmod 0644 "$tmpfile"
    mv -T "$tmpfile" "$saved/$file"
    install -T -m 0644 "$saved/$file" "$drop/$file"
    echo "$id -> $version on next start"
}

[[ $EUID == 0 ]] || die 'Run as root'
[[ -d $base && ! -L $base ]] || die "Missing or redirected directory: $base"
if [[ $# == 2 && $1 == stage ]]; then
    stage "$2"
elif [[ $# -ge 3 && $1 == assign ]]; then
    version=$2
    version_ok "$version"
    [[ -d $servers && ! -L $servers ]] || die "Missing or redirected directory: $servers"
    [[ ! -L $store && ! -L $store/$version ]] || die "Redirected runtime: $store/$version"
    [[ -x $store/$version/dotnet/dotnet && -s $store/$version/tModLoader.dll ]] || die "Stage $version first"
    shift 2
    for id in "$@"; do prepare "$id"; done
    for id in "$@"; do assign "$version" "$id"; done
    systemctl daemon-reload
else
    die 'Usage: shared-runtime.sh stage <linux-runtime-dir> | assign <version> <stopped-server> ...'
fi
