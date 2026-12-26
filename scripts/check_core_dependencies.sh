#!/bin/sh
set -eu

module=$(go list -m)
deps=$(go list -deps ./internal/ports ./internal/contract ./internal/task ./internal/application ./internal/parent ./internal/runtime ./internal/verification ./internal/gitops)
for pkg in $deps; do
    case "$pkg/" in
        "$module/internal/webhook/"*)
            echo "Task execution depends on provider-specific business operations in $pkg" >&2
            exit 1
            ;;
    esac
done

go run ./scripts/coredeps "$module"
