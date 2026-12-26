#!/bin/sh
# 构建时按 projects.json 里的 install 字段安装项目。没有 install 字段的项目不处理。
# 用法: install.sh <projects.json> <安装目录>
set -eu
config="$1"
apps="$2"

fail() { echo "[install] $name: $1" >&2; exit 1; }

names=$(jq -r '.projects[] | select(.install != null and .enabled != false) | .name' "$config")

for name in $names; do
  case "$name" in *[!a-z0-9_-]*) fail "name 只能用小写字母、数字、- 和 _" ;; esac
  get() { jq -r --arg n "$name" --arg k "$1" '.projects[] | select(.name == $n) | .install[$k] // ""' "$config"; }
  url=$(get url); image=$(get image); path=$(get path); sum=$(get sha256)
  dest="$apps/$name"
  [ ! -e "$dest" ] || fail "$dest 已存在,名称与内置项目重复"
  work=$(mktemp -d)
  mkdir "$work/root"

  if [ -n "$url" ] && [ -z "$image" ]; then
    echo "[install] $name <- $url"
    curl -fSL --retry 3 -o "$work/download" "$url"
    if [ -n "$sum" ]; then
      echo "$sum  $work/download" | sha256sum -c - || fail "sha256 不匹配"
    fi
    case "$url" in
      *.tar.gz|*.tgz|*.tar.xz) tar -xf "$work/download" -C "$work/root" ;;
      *.zip) unzip -q "$work/download" -d "$work/root" ;;
      *) cp "$work/download" "$work/root/$name"; path="$name" ;;
    esac
  elif [ -n "$image" ] && [ -z "$url" ]; then
    echo "[install] $name <- $image"
    [ -n "$path" ] || fail "使用 image 时必须填写 path"
    crane export --platform linux/amd64 ${CRANE_FLAGS:-} "$image" "$work/image.tar"
    tar -xf "$work/image.tar" -C "$work/root" --exclude='dev/*'
  else
    fail "install 里必须且只能填写 url 或 image"
  fi

  [ -n "$path" ] || fail "压缩包必须填写 path(包内的程序文件或目录)"
  case "/$path/" in */../*) fail "path 不能包含 .." ;; esac
  src="$work/root/${path#/}"
  if [ -d "$src" ]; then        # 目录(Node 项目):整个目录作为项目目录
    mkdir -p "$dest"
    cp -a "$src/." "$dest/"
  elif [ -f "$src" ]; then      # 单个程序:改名为项目名
    mkdir -p "$dest"
    cp "$src" "$dest/$name"
    chmod 0755 "$dest/$name"
  else
    fail "找不到 path: $path"
  fi
  rm -rf "$work"
done
