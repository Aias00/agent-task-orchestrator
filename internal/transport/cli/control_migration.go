package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func runControlMigration(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Use ato system control-migration inspect, migrate, verify or rollback.", nil))
	}
	fs := flag.NewFlagSet(argv[0], flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	planPath := fs.String("plan", "", "path to the offline migration plan")
	offline := fs.Bool("offline", false, "confirm the source and candidate have no writers or in-flight effects")
	expect := fs.String("expect", "", "source_sha256 from inspect")
	if err := fs.Parse(argv[1:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if fs.NArg() != 0 || !filepath.IsAbs(*planPath) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Supply an absolute --plan path.", nil))
	}
	f, err := openRegularNoFollow(*planPath)
	if err != nil {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "Could not open the plan file.", nil))
	}
	defer f.Close()
	raw, err := platform.ReadRegular(f, 1<<20)
	if err != nil {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "Could not read the plan file.", nil))
	}
	if _, err := validate.StrictObject(raw); err != nil {
		return emit(opts, envelope.Fail(ports.ErrInvalidJSON, "", nil))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var plan host.ControlMigrationPlan
	if decoder.Decode(&plan) != nil || decoder.Decode(new(any)) != io.EOF {
		return emit(opts, envelope.Fail(ports.ErrInvalidJSON, "", nil))
	}
	report, err := host.ControlMigration(ctx, argv[0], plan, *offline, ports.SHA256(*expect))
	return emitValue(opts, report, err)
}
