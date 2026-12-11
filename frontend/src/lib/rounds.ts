// The round counts the daemon accepts for its repair loops. Both the global
// settings form and (later) a project override must agree on the bounds: a
// number field can be typed into 0 or 999 even when it has min/max attributes.
export const ROUNDS_MIN = 1;
export const ROUNDS_MAX = 20;

/** parseRounds returns a round count in [1, 20], or null when invalid. */
export function parseRounds(value: unknown): number | null {
	if (typeof value === 'number') {
		return Number.isInteger(value) && value >= ROUNDS_MIN && value <= ROUNDS_MAX ? value : null;
	}
	if (typeof value !== 'string') return null;
	const text = value.trim();
	if (!/^\d+$/.test(text)) return null;
	const rounds = Number(text);
	return rounds >= ROUNDS_MIN && rounds <= ROUNDS_MAX ? rounds : null;
}
