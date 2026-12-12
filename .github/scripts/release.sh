#!/usr/bin/env bash
set -euo pipefail

TAG="${TAG:-}"
DRY_RUN="${DRY_RUN:-0}"
REPO_URL="${REPO_URL:-https://github.com/goairix/fs}"
CMD="${1:-}"

die() {
    echo "release.sh: $*" >&2
    exit 1
}

emit_kv() {
    local k="$1"
    local v="$2"
    if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
        printf '%s=%s\n' "$k" "$v" >> "$GITHUB_OUTPUT"
    fi
    if [[ "$DRY_RUN" == "1" || -z "${GITHUB_OUTPUT:-}" ]]; then
        printf '%s=%s\n' "$k" "$v"
    fi
}

parse_and_validate_tag() {
    [[ -n "$TAG" ]] || die "TAG env var is required"

    # 仅接受 v2 根模块或 driver/<name>/v2.*、observability/<name>/v2.* 子模块 tag
    local re='^((driver|observability)/[a-z0-9-]+/)?(v2\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?)$'
    if [[ ! "$TAG" =~ $re ]]; then
        die "invalid v2 tag format: '$TAG'"
    fi

    TAG_PREFIX="${BASH_REMATCH[1]}"
    VERSION="${BASH_REMATCH[3]}"

    if [[ -z "$TAG_PREFIX" ]]; then
        MODULE_DIR="."
        TITLE="fs ${VERSION}"
        EXPECTED_MOD_PATH="github.com/goairix/fs/v2"
    else
        MODULE_DIR="${TAG_PREFIX%/}"
        TITLE="${MODULE_DIR} ${VERSION}"
        EXPECTED_MOD_PATH="github.com/goairix/fs/${MODULE_DIR}/v2"
    fi

    local gomod="${MODULE_DIR}/go.mod"
    [[ -f "$gomod" ]] || die "go.mod not found for tag '$TAG' at '$gomod'"

    MODULE_PATH="$(awk '$1 == "module" { print $2; exit }' "$gomod")"
    [[ -n "$MODULE_PATH" ]] || die "failed to parse module path from '$gomod'"
    if [[ "$MODULE_PATH" != */v2 ]]; then
        die "module path '$MODULE_PATH' in '$gomod' must end with /v2"
    fi
    if [[ "$MODULE_PATH" != "$EXPECTED_MOD_PATH" ]]; then
        die "module path '$MODULE_PATH' in '$gomod' does not match expected '$EXPECTED_MOD_PATH'"
    fi

    if [[ "$VERSION" == *-* ]]; then
        PRERELEASE="true"
    else
        PRERELEASE="false"
    fi

    # 校验 tag 在当前 git 仓库中存在
    if ! git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null 2>&1; then
        die "git tag '${TAG}' does not exist"
    fi

    # 计算 Latest：仅根模块正式版且是全部根模块 v2.* 正式版中的最高版本
    LATEST="false"
    if [[ "$MODULE_DIR" == "." && "$PRERELEASE" == "false" ]]; then
        local highest=""
        local stable_re='^v2\.[0-9]+\.[0-9]+$'
        local t
        while IFS= read -r t; do
            [[ -z "$t" ]] && continue
            if [[ "$t" =~ $stable_re ]]; then
                highest="$t"
                break
            fi
        done < <(git -c versionsort.suffix=- tag -l 'v2.*' --sort=-v:refname)
        if [[ "$highest" == "$TAG" ]]; then
            LATEST="true"
        fi
    fi

    # 计算 previous_tag：同一模块下按版本号排序的前一个 v2.* tag；正式版只与正式版比较
    PREVIOUS_TAG=""
    local seen_current="0"
    local cand_re
    if [[ "$PRERELEASE" == "false" ]]; then
        cand_re="^${TAG_PREFIX}v2\.[0-9]+\.[0-9]+$"
    else
        cand_re="^${TAG_PREFIX}v2\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$"
    fi

    local t
    while IFS= read -r t; do
        [[ -z "$t" ]] && continue
        if [[ ! "$t" =~ $cand_re ]]; then
            continue
        fi
        if [[ "$seen_current" == "1" ]]; then
            PREVIOUS_TAG="$t"
            break
        fi
        if [[ "$t" == "$TAG" ]]; then
            seen_current="1"
        fi
    done < <(git -c versionsort.suffix=- tag -l "${TAG_PREFIX}v2.*" --sort=-v:refname)
}

generate_notes() {
    local notes_file="${NOTES_FILE:-}"
    if [[ -z "$notes_file" ]]; then
        local safe_tag="${TAG//\//-}"
        notes_file="${RUNNER_TEMP:-/tmp}/release-notes-${safe_tag}.md"
    fi
    mkdir -p "$(dirname "$notes_file")"

    local range="$TAG"
    if [[ -n "$PREVIOUS_TAG" ]]; then
        range="${PREVIOUS_TAG}..${TAG}"
    else
        # 首个 v2.* tag 仅采集 v2 重构以来的提交，排除祖先中已有的 v0.* 历史提交
        local last_v0=""
        last_v0="$(git -c versionsort.suffix=- tag --merged "$TAG" -l 'v0.*' --sort=-v:refname | head -n 1 || true)"
        if [[ -n "$last_v0" ]]; then
            range="${last_v0}..${TAG}"
        fi
    fi

    local pathspecs=()
    if [[ "$MODULE_DIR" == "." ]]; then
        pathspecs+=(".")
        local f
        while IFS= read -r f; do
            [[ -z "$f" ]] && continue
            if [[ "$f" != "go.mod" && "$f" == */go.mod ]]; then
                local nested_dir="${f%/go.mod}"
                pathspecs+=(":(exclude)${nested_dir}")
            fi
        done < <(git ls-tree -r --name-only "$TAG")
    else
        pathspecs+=("$MODULE_DIR")
    fi

    local g_feat=""
    local g_fix=""
    local g_perf=""
    local g_refactor=""
    local g_docs=""
    local g_other=""

    local cc_re='^([a-zA-Z]+)(\([^)]*\))?!?:[[:space:]]'
    local line hash subj prefix entry
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        hash="${line%%	*}"
        subj="${line#*	}"
        entry="- ${subj} (${hash})"
        if [[ "$subj" =~ $cc_re ]]; then
            prefix="$(printf '%s' "${BASH_REMATCH[1]}" | tr '[:upper:]' '[:lower:]')"
        else
            prefix=""
        fi
        case "$prefix" in
            feat)     g_feat="${g_feat}${entry}"$'\n' ;;
            fix)      g_fix="${g_fix}${entry}"$'\n' ;;
            perf)     g_perf="${g_perf}${entry}"$'\n' ;;
            refactor) g_refactor="${g_refactor}${entry}"$'\n' ;;
            docs)     g_docs="${g_docs}${entry}"$'\n' ;;
            *)        g_other="${g_other}${entry}"$'\n' ;;
        esac
    done < <(git log --no-merges --format=$'%h\t%s' "$range" -- "${pathspecs[@]}")

    {
        echo "## 变更说明"
        echo ""
        local any="0"
        if [[ -n "$g_feat" ]]; then
            echo "### 新功能"
            echo ""
            printf '%s\n' "$g_feat"
            any="1"
        fi
        if [[ -n "$g_fix" ]]; then
            echo "### 问题修复"
            echo ""
            printf '%s\n' "$g_fix"
            any="1"
        fi
        if [[ -n "$g_perf" ]]; then
            echo "### 性能优化"
            echo ""
            printf '%s\n' "$g_perf"
            any="1"
        fi
        if [[ -n "$g_refactor" ]]; then
            echo "### 重构"
            echo ""
            printf '%s\n' "$g_refactor"
            any="1"
        fi
        if [[ -n "$g_docs" ]]; then
            echo "### 文档"
            echo ""
            printf '%s\n' "$g_docs"
            any="1"
        fi
        if [[ -n "$g_other" ]]; then
            echo "### 其他"
            echo ""
            printf '%s\n' "$g_other"
            any="1"
        fi
        if [[ "$any" == "0" ]]; then
            echo "无代码变更。"
            echo ""
        fi

        echo "## 安装"
        echo ""
        echo '```bash'
        echo "go get ${MODULE_PATH}@${VERSION}"
        echo '```'

        if [[ -n "$PREVIOUS_TAG" ]]; then
            echo ""
            echo "**Full Changelog**: ${REPO_URL}/compare/${PREVIOUS_TAG}...${TAG}"
        fi
    } > "$notes_file"

    NOTES_FILE_OUT="$notes_file"
}

cmd_resolve() {
    parse_and_validate_tag
    generate_notes

    emit_kv "module_dir" "$MODULE_DIR"
    emit_kv "module_path" "$MODULE_PATH"
    emit_kv "version" "$VERSION"
    emit_kv "title" "$TITLE"
    emit_kv "prerelease" "$PRERELEASE"
    emit_kv "latest" "$LATEST"
    emit_kv "previous_tag" "$PREVIOUS_TAG"
    emit_kv "notes_file" "$NOTES_FILE_OUT"
}

cmd_verify() {
    parse_and_validate_tag

    local gomod="${MODULE_DIR}/go.mod"

    # 1. 不得包含 replace 指令
    if grep -qE '^[[:space:]]*replace([[:space:]]|\()' "$gomod"; then
        die "${gomod} must not contain replace directives"
    fi

    # 2. 根模块不得含任何 require；子模块依赖 fs/v2 必须为已发布 tag（非伪版本号）
    if [[ "$MODULE_DIR" == "." ]]; then
        if grep -qE '^[[:space:]]*require([[:space:]]|\()' "$gomod"; then
            die "root go.mod must not contain any require directives"
        fi
    else
        local fs_ver
        fs_ver="$(awk '
            /^[[:space:]]*require[[:space:]]+github\.com\/goairix\/fs\/v2[[:space:]]+/ { print $3; exit }
            /^[[:space:]]*github\.com\/goairix\/fs\/v2[[:space:]]+/ { print $2; exit }
        ' "$gomod")"
        [[ -n "$fs_ver" ]] || die "${gomod} must require github.com/goairix/fs/v2"
        local pseudo_re1='-[0-9]{14}-[0-9a-f]{12}$'
        local pseudo_re2='\.0\.[0-9]{14}-[0-9a-f]{12}$'
        local semver_re='^v2\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
        if [[ "$fs_ver" =~ $pseudo_re1 || "$fs_ver" =~ $pseudo_re2 ]]; then
            die "${gomod} depends on pseudo-version '${fs_ver}' of github.com/goairix/fs/v2; must be a released tag"
        fi
        if [[ ! "$fs_ver" =~ $semver_re ]]; then
            die "${gomod} depends on invalid fs/v2 version '${fs_ver}'"
        fi
    fi

    # 3. GOWORK=off go mod tidy 无变更
    local backup_dir
    backup_dir="$(mktemp -d)"
    cp "$gomod" "${backup_dir}/go.mod"
    if [[ -f "${MODULE_DIR}/go.sum" ]]; then
        cp "${MODULE_DIR}/go.sum" "${backup_dir}/go.sum"
    fi

    # 仅对本仓库刚发布的模块直连 GitHub，避免紧接发布子模块时被 proxy.golang.org 负缓存阻塞；
    # Go 的 module.MatchPrefixPatterns 中 * 不跨 / 匹配，使用无 /* 前缀即可覆盖所有深层子模块，
    # 同时追加保留调用环境已有的 GONOPROXY/GONOSUMDB；所有第三方依赖仍正常走 GOPROXY 与 GOSUMDB 校验。
    local noproxy="${GONOPROXY:+${GONOPROXY},}github.com/goairix/fs"
    local nosumdb="${GONOSUMDB:+${GONOSUMDB},}github.com/goairix/fs"
    (cd "$MODULE_DIR" && GOWORK=off GONOPROXY="$noproxy" GONOSUMDB="$nosumdb" go mod tidy)

    local tidy_dirty="0"
    if ! cmp -s "${backup_dir}/go.mod" "$gomod"; then
        tidy_dirty="1"
    fi
    if [[ -f "${backup_dir}/go.sum" ]]; then
        if [[ ! -f "${MODULE_DIR}/go.sum" ]] || ! cmp -s "${backup_dir}/go.sum" "${MODULE_DIR}/go.sum"; then
            tidy_dirty="1"
        fi
    elif [[ -f "${MODULE_DIR}/go.sum" ]]; then
        tidy_dirty="1"
    fi

    # 恢复原文件避免污染工作树
    cp "${backup_dir}/go.mod" "$gomod"
    if [[ -f "${backup_dir}/go.sum" ]]; then
        cp "${backup_dir}/go.sum" "${MODULE_DIR}/go.sum"
    else
        rm -f "${MODULE_DIR}/go.sum"
    fi
    rm -rf "$backup_dir"

    if [[ "$tidy_dirty" == "1" ]]; then
        die "go mod tidy produced changes in ${MODULE_DIR}; commit tidy go.mod/go.sum before tagging"
    fi

    # 4. GOWORK=off go vet 与 go test -race
    (cd "$MODULE_DIR" && GOWORK=off GONOPROXY="$noproxy" GONOSUMDB="$nosumdb" go vet ./... && GOWORK=off GONOPROXY="$noproxy" GONOSUMDB="$nosumdb" go test -count=1 -race ./...)
}

cmd_publish() {
    parse_and_validate_tag
    local notes_file="${NOTES_FILE:-}"
    if [[ -z "$notes_file" || ! -f "$notes_file" ]]; then
        generate_notes
        notes_file="$NOTES_FILE_OUT"
    fi

    local flags=(--title "$TITLE" --notes-file "$notes_file")
    if [[ "$PRERELEASE" == "true" ]]; then
        flags+=(--prerelease --latest=false)
    elif [[ "$LATEST" == "true" ]]; then
        flags+=(--latest)
    else
        flags+=(--latest=false)
    fi

    if [[ "$DRY_RUN" == "1" ]]; then
        echo "DRY_RUN: gh release create/edit ${TAG} ${flags[*]}"
        return 0
    fi

    if gh release view "$TAG" >/dev/null 2>&1; then
        gh release edit "$TAG" "${flags[@]}"
    else
        gh release create "$TAG" --verify-tag "${flags[@]}"
    fi
}

cmd_warm() {
    parse_and_validate_tag
    if [[ "$DRY_RUN" == "1" ]]; then
        echo "DRY_RUN: GOPROXY=https://proxy.golang.org GOWORK=off go list -m ${MODULE_PATH}@${VERSION}"
        return 0
    fi
    local tmp
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' RETURN
    if ! (cd "$tmp" && GOPROXY=https://proxy.golang.org GOWORK=off go list -m "${MODULE_PATH}@${VERSION}"); then
        echo "::warning::Failed to warm Go module proxy for ${MODULE_PATH}@${VERSION}" >&2
    fi
}

case "$CMD" in
    resolve) cmd_resolve ;;
    verify)  cmd_verify ;;
    publish) cmd_publish ;;
    warm)    cmd_warm ;;
    *)       die "usage: $0 {resolve|verify|publish|warm}" ;;
esac
