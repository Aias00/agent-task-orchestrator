// Offline runtime for the production bridge's framed protocol. It launches no peer.
import { createHash } from "node:crypto";
import { appendFileSync, readFileSync } from "node:fs";

export const createMemorySessionStore = () => ({});
export function createAgentRegistry(options) {
    if (options.allowPackageExecFallback !== false) throw new Error("package fallback enabled");
    return options;
}

export function createAcpRuntime(options) {
    const scenario = readFileSync(options.cwd + "/scenario", "utf8");
    const seen = (event) => appendFileSync(options.cwd + "/events", event + "\n");
    const session = "synthetic-session";
    const launchId = "fixture-launch";
    if (options.permissionMode !== "deny-all" || options.fs !== false || options.terminal !== false ||
        options.mcpServers.length || options.elicitationModes.length || !options.processGroupCleanup) {
        throw new Error("unsafe options");
    }
    const mode = (currentModeId) => options.onAcpMessage("inbound", {
        method: "session/update", params: {
            sessionId: session, update: { sessionUpdate: "current_mode_update", currentModeId },
        },
    });
    let cancelPending;
    return {
        async ensureSession() {
            options.processLifecycle.onBeforeSpawn();
            await options.processLifecycle.onOwnedProcessStarted({
                launchId, pid: process.pid, processGroupId: process.pid, birthIdentity: "synthetic",
            });
            options.onAcpMessage("outbound", { method: "session/new", id: 1 });
            options.onAcpMessage("inbound", {
                id: 1, result: { sessionId: session, modes: {
                    currentModeId: "auto", availableModes: scenario === "no_mode" ? [] : [{ id: "read-only" }],
                } },
            });
            return { backendSessionId: session };
        },
        async setMode() {
            if (scenario === "mode_race") mode("auto");
        },
        startTurn(args) {
            const identity = {
                requestId: args.requestId, turnId: "fixture-turn", acpxRecordId: "fixture-record",
                backendSessionId: session, rpcRequestId: 2,
            };
            const dispatch = (async () => {
                const approved = await args.beforePromptDispatch({
                    ...identity, launchId,
                    backendSessionIdSha256: createHash("sha256").update(session).digest("hex"),
                });
                if (!approved) throw new Error("dispatch rejected");
                seen("dispatched");
                if (scenario === "permission") {
                    if ((await options.onPermissionRequest()).outcome !== "cancel") throw new Error("permission allowed");
                    throw new Error("permission rejected");
                }
                if (scenario === "breach") {
                    mode("auto");
                    mode("read-only");
                    throw new Error("read-only breached");
                }
                if (scenario === "hold") {
                    await new Promise((resolve) => { cancelPending = resolve; });
                }
            })();
            return {
                result: dispatch.then(() => ({ status: "completed", stopReason: "end_turn" })),
                assurance: dispatch.then(() => ({
                    schemaVersion: 1, identity, delivery: "finished", transport: "response", turnStatus: "completed",
                    cancellation: { requested: scenario === "hold", notificationWritten: true, acknowledged: true },
                })),
                promptStarted: dispatch,
                events: (async function* () {
                    await dispatch;
                    yield { type: "text_delta", tag: "agent_message_chunk", text: '{"verdict":"approve"}' };
                })(),
                async cancel({ timeoutMs }) {
                    if (timeoutMs > 500) throw new Error("unbounded cancellation");
                    seen("cancel");
                    cancelPending?.();
                },
            };
        },
        async shutdown() {
            seen("shutdown");
            options.processLifecycle.onOwnedProcessCleanup({
                launchId, groupDisposition: "verified_gone", rootExit: 0,
            });
        },
    };
}
