export const createMemorySessionStore = () => ({});
export const createAgentRegistry = () => ({});
export function createAcpRuntime(options) {
    const session = "fixture-session";
    const lifecycle = options.processLifecycle;
    return {
        async ensureSession() {
            await lifecycle.onOwnedProcessStarted({
                launchId: "fixture-launch", pid: 1, processGroupId: 1, birthIdentity: "fixture",
            });
            options.onAcpMessage("outbound", {id: 1, method: "session/new"});
            options.onAcpMessage("inbound", {id: 1, result: {sessionId: session, modes: {
                availableModes: [{id: "read-only"}], currentModeId: "read-only",
            }}});
            return {backendSessionId: session};
        },
        startTurn(input) {
            const ids = {requestId: input.requestId, turnId: "turn", acpxRecordId: "record",
                         backendSessionId: session, rpcRequestId: 2};
            const dispatch = input.beforePromptDispatch({...ids, launchId: "fixture-launch",
                backendSessionIdSha256: "d6440983c454c2e5999fdb66bbe9cf5f89a8f5847d6c9578ef14afd26eee122c"});
            return {
                promptStarted: dispatch,
                async *eventsGenerator() {
                    if (!await dispatch || input.text === "output") throw Error("stream failure");
                    yield {type: "text_delta", tag: "agent_message_chunk", text: "{}"};
                },
                get events() { return this.eventsGenerator(); },
                result: dispatch.then(ok => {
                    if (!ok || input.text === "result") throw Error("turn failure");
                    return {status: "completed", stopReason: "end_turn"};
                }),
                assurance: dispatch.then(ok => ({
                    schemaVersion: 1, delivery: ok ? "finished" : "unsent", identity: ids,
                    transport: "response", turnStatus: "completed",
                    cancellation: {requested: false, notificationWritten: false, acknowledged: false},
                })),
                cancel: async () => {},
            };
        },
        async shutdown() {
            lifecycle.onOwnedProcessCleanup({launchId: "fixture-launch", groupDisposition: "gone", rootExit: 0});
        },
    };
}
