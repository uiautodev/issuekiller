// One project's overrides live in config.repos, whichever of the three shapes
// that list uses. These helpers read and write a single project so the project
// page can edit it without the global settings form: a field left on "follow
// global" is deleted, an all-default release block is dropped, and every other
// project (and unknown key) survives the round trip.

import { repoCodingAgent, repoEntry, repoObjects, repoString } from './repos.ts';

export interface ProjectDraft {
	agent: string;
	model: string;
	language: string;
	releaseEnabled: boolean;
	releaseInterval: string;
	releaseTime: string;
	releaseVPrefix: boolean;
}

/** A repo's scheduled release, after the built-in defaults are filled in. */
export interface ReleaseValue {
	enabled: boolean;
	intervalDays: number;
	time: string;
	vPrefix: boolean;
}

// HH:MM in 24-hour form; the browser's time input only emits this, but a
// config edited by hand may not.
export const RELEASE_TIME = /^([01]\d|2[0-3]):[0-5]\d$/;
export const RELEASE_DEFAULT_TIME = '09:00';

/** The agents the daemon knows, shown until /api/detect answers. */
export const FALLBACK_AGENTS = [
	{ id: 'opencode', name: 'opencode' },
	{ id: 'claude', name: 'Claude Code' },
	{ id: 'codex', name: 'Codex CLI' }
];

// The keys this page owns. Everything else in a repo entry (approvers,
// mode, worktreeRoot, autoReview, ...) is left untouched.
const EDITABLE = ['codingAgent', 'model', 'language', 'release'] as const;

function itemName(item: unknown): string {
	if (typeof item === 'string') return item.trim();
	if (item && typeof item === 'object') {
		const name = (item as { repo?: unknown }).repo;
		return typeof name === 'string' ? name.trim() : '';
	}
	return '';
}

/** Every watched repository, in the order the list uses. */
export function repoNames(repos: unknown): string[] {
	if (Array.isArray(repos)) {
		return repos.map(itemName).filter(Boolean);
	}
	if (repos && typeof repos === 'object') return Object.keys(repos);
	return [];
}

/** Whether the config still watches this repository. */
export function hasProject(repos: unknown, name: string): boolean {
	if (Array.isArray(repos)) return repos.some((item) => itemName(item) === name);
	if (repos && typeof repos === 'object') {
		return Object.prototype.hasOwnProperty.call(repos, name);
	}
	return false;
}

/** The daemon's release defaults, as sent in `defaults.release`. */
export function releaseDefaults(defaults: Record<string, unknown>): ReleaseValue {
	const raw =
		(defaults.release as
			| { enabled?: boolean; intervalDays?: number; time?: string; vPrefix?: boolean }
			| undefined) || {};
	const interval = Number(raw.intervalDays);
	return {
		enabled: raw.enabled === true,
		intervalDays: Number.isInteger(interval) && interval >= 1 ? interval : 1,
		time: typeof raw.time === 'string' && RELEASE_TIME.test(raw.time) ? raw.time : RELEASE_DEFAULT_TIME,
		vPrefix: raw.vPrefix !== false
	};
}

/** One repo's release, falling back to the defaults field by field. */
export function repoRelease(
	repos: unknown,
	name: string,
	defaults: Record<string, unknown>
): ReleaseValue {
	const base = releaseDefaults(defaults);
	const entry = repoEntry(repos, name);
	const release =
		entry && entry.release && typeof entry.release === 'object'
			? (entry.release as Record<string, unknown>)
			: {};
	const interval = Number(release.intervalDays);
	return {
		enabled: release.enabled === true,
		intervalDays: Number.isInteger(interval) && interval >= 1 ? interval : base.intervalDays,
		time:
			typeof release.time === 'string' && RELEASE_TIME.test(release.time)
				? release.time
				: base.time,
		vPrefix: typeof release.vPrefix === 'boolean' ? release.vPrefix : base.vPrefix
	};
}

/** A draft seeded from the saved config: an empty string follows the global value. */
export function projectDraft(
	repos: unknown,
	name: string,
	defaults: Record<string, unknown>
): ProjectDraft {
	const release = repoRelease(repos, name, defaults);
	return {
		agent: repoCodingAgent(repos, name),
		model: repoString(repos, name, 'model'),
		language: repoString(repos, name, 'language'),
		releaseEnabled: release.enabled,
		releaseInterval: String(release.intervalDays),
		releaseTime: release.time,
		releaseVPrefix: release.vPrefix
	};
}

export function draftRelease(draft: ProjectDraft): ReleaseValue {
	return {
		enabled: draft.releaseEnabled,
		intervalDays: Number(draft.releaseInterval),
		time: draft.releaseTime,
		vPrefix: draft.releaseVPrefix
	};
}

/** Whether anything differs from the defaults, so the project keeps a block. */
export function releaseIsSet(value: ReleaseValue, defaults: ReleaseValue): boolean {
	return (
		value.enabled ||
		Number(value.intervalDays) !== defaults.intervalDays ||
		value.time !== defaults.time ||
		value.vPrefix !== defaults.vPrefix
	);
}

/** The i18n key of the first invalid release field, or an empty string. */
export function releaseProblem(draft: ProjectDraft): string {
	if (!Number.isInteger(Number(draft.releaseInterval)) || Number(draft.releaseInterval) < 1) {
		return 'settings.releaseIntervalInvalid';
	}
	if (draft.releaseTime && !RELEASE_TIME.test(draft.releaseTime)) {
		return 'settings.releaseTimeInvalid';
	}
	return '';
}

// releaseBlock writes only what differs from the defaults: the default time
// and v prefix stay implicit so a later default change still reaches this repo.
function releaseBlock(release: ReleaseValue, defaults: ReleaseValue): Record<string, unknown> {
	const interval = Number(release.intervalDays);
	const value: Record<string, unknown> = {
		enabled: Boolean(release.enabled),
		intervalDays: Number.isInteger(interval) && interval >= 1 ? interval : defaults.intervalDays
	};
	if (release.time && release.time !== defaults.time) value.time = release.time;
	if (release.vPrefix !== defaults.vPrefix) value.vPrefix = release.vPrefix;
	return value;
}

// The entry to write into, created on demand. A plain name list only turns
// into objects when an override is actually written, so an untouched config
// keeps its compact shape; a keyed object gains the entry when it is missing.
function writableEntry(doc: Record<string, unknown>, name: string): Record<string, unknown> | null {
	const repos = doc.repos;
	if (Array.isArray(repos)) {
		const existing = repoEntry(repos, name);
		if (existing) return existing;
		repoObjects(doc, repoNames(repos));
		return repoEntry(doc.repos, name);
	}
	if (repos && typeof repos === 'object') {
		const table = repos as Record<string, unknown>;
		const entry = table[name];
		if (entry && typeof entry === 'object') return entry as Record<string, unknown>;
		const created: Record<string, unknown> = {};
		table[name] = created;
		return created;
	}
	return null;
}

function sameValue(a: unknown, b: unknown): boolean {
	return JSON.stringify(a) === JSON.stringify(b);
}

// applyProjectDraft replaces one repo's editable keys and keeps every other
// override of that repo. It reports whether the document changed, so a save
// with nothing to write never rewrites the file's shape.
export function applyProjectDraft(
	doc: Record<string, unknown>,
	defaults: Record<string, unknown>,
	name: string,
	draft: ProjectDraft
): boolean {
	if (!hasProject(doc.repos, name)) return false;
	const base = releaseDefaults(defaults);
	const release = draftRelease(draft);
	const desired: Record<string, unknown> = {};
	const assign = (key: string, value: string) => {
		if (value.trim()) desired[key] = value.trim();
	};
	assign('codingAgent', draft.agent);
	assign('model', draft.model);
	assign('language', draft.language);
	if (releaseIsSet(release, base)) desired.release = releaseBlock(release, base);

	const current = repoEntry(doc.repos, name) ?? {};
	if (EDITABLE.every((key) => sameValue(current[key], desired[key]))) return false;
	const entry = writableEntry(doc, name);
	if (!entry) return false;
	for (const key of EDITABLE) {
		if (desired[key] === undefined) delete entry[key];
		else entry[key] = desired[key];
	}
	return true;
}
