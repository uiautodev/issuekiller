// Per-project implementation concurrency shared by the global settings form.
// The daemon sizes each repository's work queue from implementParallel, and
// the form keeps the same 1–16 bounds as the setup wizard.
export const PARALLEL_MIN = 1;
export const PARALLEL_MAX = 16;
export const DEFAULT_IMPLEMENT_PARALLEL = 3;

/** parseParallel returns a concurrency in [1, 16], or null when invalid. */
export function parseParallel(value: unknown): number | null {
	if (typeof value === 'number') {
		return Number.isInteger(value) && value >= PARALLEL_MIN && value <= PARALLEL_MAX
			? value
			: null;
	}
	if (typeof value !== 'string') return null;
	const text = value.trim();
	if (!/^\d+$/.test(text)) return null;
	const count = Number(text);
	return count >= PARALLEL_MIN && count <= PARALLEL_MAX ? count : null;
}

/** parallelOrDefault keeps a valid value and falls back for a hand-edited config. */
export function parallelOrDefault(value: unknown, fallback: number): number {
	return parseParallel(value) ?? fallback;
}
