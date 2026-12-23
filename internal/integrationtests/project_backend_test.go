package integrationtests

import (
	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func bindProjectCapabilities(g *gateway.Gateway, app *application.Projects) {
	g.Backend.ProjectCommands = app
	g.Backend.ProjectQueries = app
	g.Backend.Workbench = app
	g.Backend.Resources = app
	g.Backend.Automation = app
	g.Backend.Dispatch = app
	g.Backend.Provisioning = app
	g.Backend.Identity = app
}
