import { randomBytes, timingSafeEqual } from 'node:crypto';
import type { WebSocket } from 'ws';

export interface OrchestratorLaunch {
    readonly projectId: number;
    readonly generation: symbol;
    readonly token: string;
    socket?: WebSocket;
    initialized: boolean;
    ready: boolean;
    timer?: ReturnType<typeof setTimeout>;
    deadline?: number;
    cleanup?: () => void;
}

/** Admission lives only in this process. A web-ui restart requires new launches. */
export class OrchestratorRegistry {
    private launches = new Map<number, OrchestratorLaunch>();
    constructor(private startupMs = 90_000, private reconnectMs = 45_000) {}

    reserve(projectId: number, cleanup?: () => void): OrchestratorLaunch | undefined {
        if (!Number.isSafeInteger(projectId) || projectId <= 0 || this.launches.has(projectId)) return;
        const launch: OrchestratorLaunch = {
            projectId, generation: Symbol(), token: randomBytes(32).toString('hex'),
            initialized: false, ready: false, cleanup, deadline: Date.now() + this.startupMs,
        };
        this.launches.set(projectId, launch);
        launch.timer = setTimeout(() => this.revoke(launch), this.startupMs);
        launch.timer.unref();
        return launch;
    }
    get(projectId: number): OrchestratorLaunch | undefined { return this.launches.get(projectId); }
    current(launch: OrchestratorLaunch, socket?: WebSocket): boolean {
        return this.launches.get(launch.projectId) === launch && (!socket || launch.socket === socket);
    }
    authenticate(params: URLSearchParams, authorization: string | undefined): OrchestratorLaunch | undefined {
        const ids = params.getAll('projectId');
        if (ids.length !== 1 || !/^[1-9]\d*$/.test(ids[0])) return;
        const projectId = Number(ids[0]);
        if (!Number.isSafeInteger(projectId)) return;
        const launch = this.launches.get(projectId);
        const match = /^Bearer ([a-f0-9]{64})$/.exec(authorization ?? '');
        if (!launch || !match || launch.socket || (launch.deadline !== undefined && Date.now() >= launch.deadline)) return;
        const candidate = Buffer.from(match[1]);
        const expected = Buffer.from(launch.token);
        return candidate.length === expected.length && timingSafeEqual(candidate, expected) ? launch : undefined;
    }
    attach(launch: OrchestratorLaunch, socket: WebSocket): boolean {
        if (!this.current(launch) || launch.socket || (launch.deadline !== undefined && Date.now() >= launch.deadline)) return false;
        launch.socket = socket;
        launch.ready = false;
        return true;
    }
    markReady(launch: OrchestratorLaunch, socket: WebSocket): boolean {
        if (!this.current(launch, socket) || (launch.deadline !== undefined && Date.now() >= launch.deadline)) return false;
        launch.ready = true;
        launch.deadline = undefined;
        clearTimeout(launch.timer);
        return true;
    }
    detach(launch: OrchestratorLaunch, socket: WebSocket): boolean {
        if (!this.current(launch, socket)) return false;
        launch.socket = undefined;
        launch.ready = false;
        clearTimeout(launch.timer);
        // Failed reconnect handshakes cannot keep extending admission indefinitely.
        launch.deadline ??= Date.now() + this.reconnectMs;
        launch.timer = setTimeout(() => this.revoke(launch), Math.max(0, launch.deadline - Date.now()));
        launch.timer.unref();
        return true;
    }
    revoke(launch: OrchestratorLaunch): boolean {
        if (!this.current(launch)) return false;
        this.launches.delete(launch.projectId);
        clearTimeout(launch.timer);
        const socket = launch.socket;
        launch.socket = undefined;
        launch.ready = false;
        socket?.close(1000, 'Launch ended');
        launch.cleanup?.();
        return true;
    }
}

export const orchestratorRegistry = new OrchestratorRegistry();
export function getOrchestrator(projectId: number): WebSocket | undefined {
    return orchestratorRegistry.get(projectId)?.socket;
}
export function isOrchestratorConnected(projectId: number): boolean {
    const launch = orchestratorRegistry.get(projectId);
    return !!launch?.ready && launch.socket?.readyState === 1;
}
export function sendToOrchestrator(projectId: number, message: Record<string, unknown>): boolean {
    const ws = getOrchestrator(projectId);
    if (!ws || ws.readyState !== 1) return false;
    try { ws.send(JSON.stringify(message)); return true; } catch { return false; }
}

