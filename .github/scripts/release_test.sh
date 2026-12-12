#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RELEASE_SH="${SCRIPT_DIR}/release.sh"

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT

PASS_COUNT=0
FAIL_COUNT=0

fail() {
    echo "FAIL: $*" >&2
    FAIL_COUNT=$((FAIL_COUNT + 1))
}

pass() {
    echo "PASS: $*"
    PASS_COUNT=$((PASS_COUNT + 1))
}

assert_eq() {
    local actual="$1"
    local expected="$2"
    local msg="$3"
    if [[ "$actual" != "$expected" ]]; then
        fail "$msg: got '$actual', want '$expected'"
    else
        pass "$msg"
    fi
}

assert_contains() {
    local haystack="$1"
    local needle="$2"
    local msg="$3"
    if [[ "$haystack" != *"$needle"* ]]; then
        fail "$msg: missing '$needle'"
    else
        pass "$msg"
    fi
}

assert_not_contains() {
    local haystack="$1"
    local needle="$2"
    local msg="$3"
    if [[ "$haystack" == *"$needle"* ]]; then
        fail "$msg: unexpected '$needle'"
    else
        pass "$msg"
    fi
}

get_kv() {
    local output="$1"
    local key="$2"
    printf '%s\n' "$output" | awk -F= -v k="$key" '$1 == k { sub(/^[^=]*=/, ""); print; exit }'
}

init_repo() {
    local dir="$1"
    mkdir -p "$dir"
    git -C "$dir" init -q
    git -C "$dir" config user.email "test@example.com"
    git -C "$dir" config user.name "Test User"
    git -C "$dir" checkout -q -b v2
}

# 构造标准 v2 多模块测试仓库（含祖先 v0.3.14 提交，用于验证首个 v2 tag 不回溯 v0 历史）
REPO="${TMP_ROOT}/repo"
init_repo "$REPO"

cat > "${REPO}/go.mod" <<'EOF'
module github.com/goairix/fs

go 1.24.0
EOF
git -C "$REPO" add go.mod
git -C "$REPO" commit -q -m "fix: legacy v0 commit should not appear in v2 notes"
git -C "$REPO" tag v0.3.14

cat > "${REPO}/go.mod" <<'EOF'
module github.com/goairix/fs/v2

go 1.25.0
EOF

cat > "${REPO}/fs.go" <<'EOF'
package fs

const Version = "v2"
EOF

mkdir -p "${REPO}/driver/local" "${REPO}/driver/s3" "${REPO}/observability/otel" "${REPO}/examples"

cat > "${REPO}/driver/local/local.go" <<'EOF'
package local

const Name = "local"
EOF

cat > "${REPO}/driver/s3/go.mod" <<'EOF'
module github.com/goairix/fs/driver/s3/v2

go 1.25.0

require github.com/goairix/fs/v2 v2.0.0
EOF

cat > "${REPO}/driver/s3/s3.go" <<'EOF'
package s3

const Name = "s3"
EOF

cat > "${REPO}/observability/otel/go.mod" <<'EOF'
module github.com/goairix/fs/observability/otel/v2

go 1.25.0

require github.com/goairix/fs/v2 v2.1.0
EOF

cat > "${REPO}/observability/otel/otel.go" <<'EOF'
package otel

const Name = "otel"
EOF

cat > "${REPO}/examples/go.mod" <<'EOF'
module github.com/goairix/fs/examples

go 1.25.0
EOF

cat > "${REPO}/examples/main.go" <<'EOF'
package main

func main() {}
EOF

git -C "$REPO" add .
git -C "$REPO" commit -q -m "feat: initial v2 release"
git -C "$REPO" tag v2.0.0
git -C "$REPO" tag driver/s3/v2.0.0

# 1. 首个根模块稳定版 v2.0.0
out="$(cd "$REPO" && TAG=v2.0.0 DRY_RUN=1 bash "$RELEASE_SH" resolve)"
assert_eq "$(get_kv "$out" module_dir)" "." "v2.0.0 module_dir"
assert_eq "$(get_kv "$out" module_path)" "github.com/goairix/fs/v2" "v2.0.0 module_path"
assert_eq "$(get_kv "$out" version)" "v2.0.0" "v2.0.0 version"
assert_eq "$(get_kv "$out" title)" "fs v2.0.0" "v2.0.0 title"
assert_eq "$(get_kv "$out" prerelease)" "false" "v2.0.0 prerelease"
assert_eq "$(get_kv "$out" latest)" "true" "v2.0.0 latest"
assert_eq "$(get_kv "$out" previous_tag)" "" "v2.0.0 previous_tag empty"
notes="$(cat "$(get_kv "$out" notes_file)")"
assert_contains "$notes" "go get github.com/goairix/fs/v2@v2.0.0" "v2.0.0 install cmd"
assert_not_contains "$notes" "/compare/" "v2.0.0 first tag has no compare link"
assert_not_contains "$notes" "legacy v0 commit" "v2.0.0 first tag excludes v0 history"

# 2. 根模块 verify（零依赖离线通过）
if (cd "$REPO" && TAG=v2.0.0 bash "$RELEASE_SH" verify >/dev/null 2>&1); then
    pass "v2.0.0 verify succeeds on clean zero-dep root"
else
    fail "v2.0.0 verify should succeed on clean zero-dep root"
fi

# 新增混合提交：driver/local、driver/s3、examples、根包
echo "// local fix" >> "${REPO}/driver/local/local.go"
git -C "$REPO" add driver/local/local.go
git -C "$REPO" commit -q -m "fix(local): handle edge case"

echo "// example update" >> "${REPO}/examples/main.go"
git -C "$REPO" add examples/main.go
git -C "$REPO" commit -q -m "docs: update example"

echo "// s3 feat" >> "${REPO}/driver/s3/s3.go"
git -C "$REPO" add driver/s3/s3.go
git -C "$REPO" commit -q -m "feat: a"

echo "// s3 fix" >> "${REPO}/driver/s3/s3.go"
git -C "$REPO" add driver/s3/s3.go
git -C "$REPO" commit -q -m "fix(s3): b"

echo "// s3 chore" >> "${REPO}/driver/s3/s3.go"
git -C "$REPO" add driver/s3/s3.go
git -C "$REPO" commit -q -m "chore: c"

git -C "$REPO" tag v2.1.0-beta.1
git -C "$REPO" tag driver/s3/v2.0.1

# 3. 预发布 v2.1.0-beta.1
out="$(cd "$REPO" && TAG=v2.1.0-beta.1 DRY_RUN=1 bash "$RELEASE_SH" resolve)"
assert_eq "$(get_kv "$out" prerelease)" "true" "v2.1.0-beta.1 prerelease"
assert_eq "$(get_kv "$out" latest)" "false" "v2.1.0-beta.1 latest"
assert_eq "$(get_kv "$out" previous_tag)" "v2.0.0" "v2.1.0-beta.1 previous_tag"
notes="$(cat "$(get_kv "$out" notes_file)")"
assert_contains "$notes" "fix(local): handle edge case" "root notes include driver/local"
assert_not_contains "$notes" "docs: update example" "root notes exclude examples/"
assert_not_contains "$notes" "fix(s3): b" "root notes exclude driver/s3/"
assert_contains "$notes" "https://github.com/goairix/fs/compare/v2.0.0...v2.1.0-beta.1" "root beta compare link"

# 4. 子模块 driver/s3/v2.0.1
out="$(cd "$REPO" && TAG=driver/s3/v2.0.1 DRY_RUN=1 bash "$RELEASE_SH" resolve)"
assert_eq "$(get_kv "$out" module_dir)" "driver/s3" "s3 module_dir"
assert_eq "$(get_kv "$out" module_path)" "github.com/goairix/fs/driver/s3/v2" "s3 module_path"
assert_eq "$(get_kv "$out" title)" "driver/s3 v2.0.1" "s3 title"
assert_eq "$(get_kv "$out" latest)" "false" "s3 latest"
assert_eq "$(get_kv "$out" previous_tag)" "driver/s3/v2.0.0" "s3 previous_tag"
notes="$(cat "$(get_kv "$out" notes_file)")"
assert_contains "$notes" "### 新功能" "s3 notes feat group"
assert_contains "$notes" "feat: a" "s3 notes feat commit"
assert_contains "$notes" "### 问题修复" "s3 notes fix group"
assert_contains "$notes" "fix(s3): b" "s3 notes fix commit"
assert_contains "$notes" "### 其他" "s3 notes other group"
assert_contains "$notes" "chore: c" "s3 notes chore commit"
assert_not_contains "$notes" "handle edge case" "s3 notes exclude driver/local"
assert_contains "$notes" "go get github.com/goairix/fs/driver/s3/v2@v2.0.1" "s3 install cmd"
assert_contains "$notes" "https://github.com/goairix/fs/compare/driver/s3/v2.0.0...driver/s3/v2.0.1" "s3 compare link"

# 5. 已有 v2.1.0 时推送 v2.0.1：latest=false 且 previous_tag=v2.0.0（正式版只与正式版比较）
echo "// root 2.1.0" >> "${REPO}/fs.go"
git -C "$REPO" add fs.go
git -C "$REPO" commit -q -m "feat: add 2.1.0"
git -C "$REPO" tag v2.1.0

echo "// root 2.0.1" >> "${REPO}/fs.go"
git -C "$REPO" add fs.go
git -C "$REPO" commit -q -m "fix: patch 2.0.1"
git -C "$REPO" tag v2.0.1

out="$(cd "$REPO" && TAG=v2.0.1 DRY_RUN=1 bash "$RELEASE_SH" resolve)"
assert_eq "$(get_kv "$out" latest)" "false" "v2.0.1 not latest when v2.1.0 exists"
assert_eq "$(get_kv "$out" previous_tag)" "v2.0.0" "v2.0.1 previous_tag skips v2.1.0 and beta"

out="$(cd "$REPO" && TAG=v2.1.0 DRY_RUN=1 bash "$RELEASE_SH" resolve)"
assert_eq "$(get_kv "$out" latest)" "true" "v2.1.0 is latest"
assert_eq "$(get_kv "$out" previous_tag)" "v2.0.1" "v2.1.0 previous_tag is v2.0.1 (stable only)"

# 6. observability/otel/v2.1.0 子模块校验
echo "// otel feat" >> "${REPO}/observability/otel/otel.go"
git -C "$REPO" add observability/otel/otel.go
git -C "$REPO" commit -q -m "feat(otel): add tracing wrapper"
git -C "$REPO" tag observability/otel/v2.1.0

out="$(cd "$REPO" && TAG=observability/otel/v2.1.0 DRY_RUN=1 bash "$RELEASE_SH" resolve)"
assert_eq "$(get_kv "$out" module_dir)" "observability/otel" "otel module_dir"
assert_eq "$(get_kv "$out" module_path)" "github.com/goairix/fs/observability/otel/v2" "otel module_path"
assert_eq "$(get_kv "$out" title)" "observability/otel v2.1.0" "otel title"
assert_eq "$(get_kv "$out" prerelease)" "false" "otel prerelease"
assert_eq "$(get_kv "$out" latest)" "false" "otel latest"
notes="$(cat "$(get_kv "$out" notes_file)")"
assert_contains "$notes" "feat(otel): add tracing wrapper" "otel notes include otel commit"
assert_not_contains "$notes" "handle edge case" "otel notes exclude driver/local"
assert_contains "$notes" "go get github.com/goairix/fs/observability/otel/v2@v2.1.0" "otel install cmd"

# 7. GONOPROXY/GONOSUMDB 追加格式（不得使用 /* 且保留原值）
if grep -q 'github.com/goairix/fs/\*' "$RELEASE_SH"; then
    fail "release.sh must not use github.com/goairix/fs/* (does not match nested submodules)"
else
    pass "release.sh uses prefix github.com/goairix/fs without /*"
fi
if (cd "$REPO" && TAG=v2.0.0 GONOPROXY="corp.example.com" GONOSUMDB="corp.example.com" bash "$RELEASE_SH" verify >/dev/null 2>&1); then
    pass "verify preserves pre-set GONOPROXY/GONOSUMDB"
else
    fail "verify failed with pre-set GONOPROXY/GONOSUMDB"
fi

# 8. 格式与路径失败用例
for bad_tag in "foo" "v2.0" "v0.3.15" "v1.0.0" "driver/unknown/v2.0.0" "other/foo/v2.1.0"; do
    if (cd "$REPO" && TAG="$bad_tag" DRY_RUN=1 bash "$RELEASE_SH" resolve >/dev/null 2>&1); then
        fail "expected failure for invalid tag '$bad_tag'"
    else
        pass "rejected invalid tag '$bad_tag'"
    fi
done

# 7. 模块路径不以 /v2 结尾失败
BAD_MOD_REPO="${TMP_ROOT}/bad_mod"
init_repo "$BAD_MOD_REPO"
cat > "${BAD_MOD_REPO}/go.mod" <<'EOF'
module github.com/goairix/fs

go 1.25.0
EOF
git -C "$BAD_MOD_REPO" add go.mod
git -C "$BAD_MOD_REPO" commit -q -m "init"
git -C "$BAD_MOD_REPO" tag v2.0.0
if (cd "$BAD_MOD_REPO" && TAG=v2.0.0 DRY_RUN=1 bash "$RELEASE_SH" resolve >/dev/null 2>&1); then
    fail "expected failure when root module path lacks /v2"
else
    pass "rejected module path without /v2 suffix"
fi

# 8. verify 失败用例：replace、子模块伪版本、根模块含 require
BAD_VERIFY_REPO="${TMP_ROOT}/bad_verify"
init_repo "$BAD_VERIFY_REPO"
cat > "${BAD_VERIFY_REPO}/go.mod" <<'EOF'
module github.com/goairix/fs/v2

go 1.25.0

require golang.org/x/sys v0.1.0
EOF
git -C "$BAD_VERIFY_REPO" add go.mod
git -C "$BAD_VERIFY_REPO" commit -q -m "root with require"
git -C "$BAD_VERIFY_REPO" tag v2.0.0
if (cd "$BAD_VERIFY_REPO" && TAG=v2.0.0 bash "$RELEASE_SH" verify >/dev/null 2>&1); then
    fail "verify should reject root go.mod with require"
else
    pass "verify rejected root go.mod with require"
fi

mkdir -p "${BAD_VERIFY_REPO}/driver/s3"
cat > "${BAD_VERIFY_REPO}/driver/s3/go.mod" <<'EOF'
module github.com/goairix/fs/driver/s3/v2

go 1.25.0

require github.com/goairix/fs/v2 v2.0.0

replace github.com/goairix/fs/v2 => ../..
EOF
git -C "$BAD_VERIFY_REPO" add driver/s3/go.mod
git -C "$BAD_VERIFY_REPO" commit -q -m "s3 with replace"
git -C "$BAD_VERIFY_REPO" tag driver/s3/v2.0.0
if (cd "$BAD_VERIFY_REPO" && TAG=driver/s3/v2.0.0 bash "$RELEASE_SH" verify >/dev/null 2>&1); then
    fail "verify should reject go.mod with replace"
else
    pass "verify rejected go.mod with replace"
fi

cat > "${BAD_VERIFY_REPO}/driver/s3/go.mod" <<'EOF'
module github.com/goairix/fs/driver/s3/v2

go 1.25.0

require github.com/goairix/fs/v2 v2.0.0-20261211000000-abcdef123456
EOF
git -C "$BAD_VERIFY_REPO" add driver/s3/go.mod
git -C "$BAD_VERIFY_REPO" commit -q -m "s3 with pseudo-version"
git -C "$BAD_VERIFY_REPO" tag driver/s3/v2.0.1
if (cd "$BAD_VERIFY_REPO" && TAG=driver/s3/v2.0.1 bash "$RELEASE_SH" verify >/dev/null 2>&1); then
    fail "verify should reject submodule pseudo-version dependency on fs/v2"
else
    pass "verify rejected submodule pseudo-version dependency on fs/v2"
fi

echo ""
echo "Summary: ${PASS_COUNT} passed, ${FAIL_COUNT} failed"
if [[ "$FAIL_COUNT" -ne 0 ]]; then
    exit 1
fi
