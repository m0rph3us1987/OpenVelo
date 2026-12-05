import os from 'os';

// Every address the server is actually reachable on, grouped so the startup
// banner can label loopback and network entries separately.
export interface ReachableAddresses {
    local: string[];
    network: string[];
}

// Unspecified bind addresses mean "every interface".
const ANY_IPV4 = '0.0.0.0';
const ANY_IPV6 = '::';

function isUnspecified(host: string): boolean {
    return host === '' || host === ANY_IPV4 || host === ANY_IPV6 || host === '::0';
}

function formatHost(host: string): string {
    // IPv6 literals need brackets inside a URL.
    return host.includes(':') ? `[${host}]` : host;
}

function isLoopback(host: string): boolean {
    return host === '127.0.0.1' || host === '::1' || host === 'localhost';
}

function interfaceAddresses(): { ipv4: string[]; ipv6: string[] } {
    const ipv4: string[] = [];
    const ipv6: string[] = [];
    for (const entries of Object.values(os.networkInterfaces())) {
        for (const entry of entries ?? []) {
            if (entry.family === 'IPv4') {
                if (!entry.internal) ipv4.push(entry.address);
            } else if (entry.family === 'IPv6' && !entry.internal) {
                // Link-local addresses need a scope id to be usable in a URL.
                if (!entry.address.toLowerCase().startsWith('fe80')) ipv6.push(entry.address);
            }
        }
    }
    return { ipv4, ipv6 };
}

// Lists the URLs a listener bound to `bindHost` is reachable on. A specific
// host yields only that host; an unspecified host yields every interface the
// process actually owns, so the printed list matches what clients can dial.
export function reachableAddresses(bindHost: string, port: number): ReachableAddresses {
    const local: string[] = [];
    const network: string[] = [];

    if (!isUnspecified(bindHost)) {
        const url = `http://${formatHost(bindHost)}:${port}`;
        return isLoopback(bindHost) ? { local: [url], network: [] } : { local: [], network: [url] };
    }

    local.push(`http://127.0.0.1:${port}`);

    const { ipv4, ipv6 } = interfaceAddresses();
    const wildcards = bindHost === ANY_IPV6 ? [...ipv4, ...ipv6] : ipv4;
    for (const address of wildcards) {
        network.push(`http://${formatHost(address)}:${port}`);
    }

    return { local, network };
}

// Human-readable startup banner listing every address the service answers on.
export function formatReachableAddresses(bindHost: string, port: number): string {
    const { local, network } = reachableAddresses(bindHost, port);
    const lines: string[] = [];
    for (const url of local) lines.push(`  Local:   ${url}`);
    for (const url of network) lines.push(`  Network: ${url}`);
    return lines.join('\n');
}
