// SPDX-License-Identifier: GPL-3.0-only

// limit returns a runner that runs at most n of the functions given to it
// at once; the rest wait their turn, in order.
export function limit(n: number) {
    let running = 0;
    const waiting: Array<() => void> = [];

    return async <T>(fn: () => Promise<T>): Promise<T> => {
        if (running >= n) {
            await new Promise<void>((resolve) => waiting.push(resolve));
        }

        running++;
        try {
            return await fn();
        } finally {
            running--;
            waiting.shift()?.();
        }
    };
}
