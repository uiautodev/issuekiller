import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
	applyProjectDraft,
	hasProject,
	projectDraft,
	repoNames,
	releaseDefaults,
	releaseProblem,
	type ProjectDraft
} from './project-config.ts';

const DEFAULTS = {
	release: { enabled: false, intervalDays: 1, time: '09:00', vPrefix: true }
};

function draft(overrides: Partial<ProjectDraft> = {}): ProjectDraft {
	return {
		agent: '',
		model: '',
		language: '',
		releaseEnabled: false,
		releaseInterval: '1',
		releaseTime: '09:00',
		releaseVPrefix: true,
		...overrides
	};
}

test('repoNames reads every repos shape', () => {
	assert.deepEqual(repoNames(['a/b', 'c/d']), ['a/b', 'c/d']);
	assert.deepEqual(repoNames([{ repo: 'a/b' }, { repo: ' c/d ' }]), ['a/b', 'c/d']);
	assert.deepEqual(repoNames({ 'a/b': {}, 'c/d': {} }), ['a/b', 'c/d']);
	assert.deepEqual(repoNames(undefined), []);
});

test('hasProject only accepts a watched repo', () => {
	assert.equal(hasProject(['a/b'], 'a/b'), true);
	assert.equal(hasProject([{ repo: 'a/b' }], 'a/b'), true);
	assert.equal(hasProject({ 'a/b': {} }, 'a/b'), true);
	assert.equal(hasProject(['a/b'], 'x/y'), false);
	assert.equal(hasProject({}, 'a/b'), false);
});

test('projectDraft reads the overrides and leaves follow-global empty', () => {
	const repos = {
		'a/b': { codingAgent: 'claude', model: ' sonnet ', language: 'zh' },
		'c/d': {}
	};
	assert.deepEqual(projectDraft(repos, 'a/b', DEFAULTS), {
		agent: 'claude',
		model: 'sonnet',
		language: 'zh',
		releaseEnabled: false,
		releaseInterval: '1',
		releaseTime: '09:00',
		releaseVPrefix: true
	});
	assert.equal(projectDraft(repos, 'c/d', DEFAULTS).agent, '');
	// A configured time replaces the default, the rest keeps following it.
	assert.equal(
		projectDraft({ 'a/b': { release: { time: '21:30' } } }, 'a/b', DEFAULTS).releaseTime,
		'21:30'
	);
});

test('applyProjectDraft writes only the selected project', () => {
	const doc: Record<string, unknown> = {
		repos: {
			'a/b': { model: 'sonnet', approvers: ['me'] },
			'c/d': { codingAgent: 'codex' }
		},
		customKey: 42
	};
	const changed = applyProjectDraft(
		doc,
		DEFAULTS,
		'a/b',
		draft({
			agent: 'claude',
			model: 'sonnet',
			language: 'en',
			releaseEnabled: true,
			releaseInterval: '7'
		})
	);
	assert.equal(changed, true);
	assert.deepEqual(doc.repos, {
		'a/b': {
			model: 'sonnet',
			approvers: ['me'],
			codingAgent: 'claude',
			language: 'en',
			release: { enabled: true, intervalDays: 7 }
		},
		'c/d': { codingAgent: 'codex' }
	});
	assert.equal(doc.customKey, 42);
});

test('applyProjectDraft deletes a key cleared back to follow-global', () => {
	const doc: Record<string, unknown> = {
		repos: { 'a/b': { codingAgent: 'claude', model: 'sonnet', language: 'zh' } }
	};
	applyProjectDraft(doc, DEFAULTS, 'a/b', draft({ agent: 'claude', model: 'sonnet' }));
	assert.deepEqual((doc.repos as Record<string, Record<string, unknown>>)['a/b'], {
		codingAgent: 'claude',
		model: 'sonnet'
	});
});

test('applyProjectDraft keeps an all-default release block out of the file', () => {
	const doc: Record<string, unknown> = {
		repos: { 'a/b': { release: { enabled: true, intervalDays: 3, time: '12:00', vPrefix: false } } }
	};
	applyProjectDraft(doc, DEFAULTS, 'a/b', draft());
	assert.equal('release' in (doc.repos as Record<string, Record<string, unknown>>)['a/b'], false);
});

test('applyProjectDraft writes only the release fields that differ', () => {
	const doc: Record<string, unknown> = { repos: { 'a/b': {} } };
	applyProjectDraft(
		doc,
		DEFAULTS,
		'a/b',
		draft({ releaseEnabled: true, releaseInterval: '2', releaseTime: '09:00', releaseVPrefix: true })
	);
	assert.deepEqual((doc.repos as Record<string, Record<string, unknown>>)['a/b'].release, {
		enabled: true,
		intervalDays: 2
	});

	applyProjectDraft(
		doc,
		DEFAULTS,
		'a/b',
		draft({ releaseEnabled: true, releaseInterval: '2', releaseTime: '21:00', releaseVPrefix: false })
	);
	assert.deepEqual((doc.repos as Record<string, Record<string, unknown>>)['a/b'].release, {
		enabled: true,
		intervalDays: 2,
		time: '21:00',
		vPrefix: false
	});
});

test('applyProjectDraft leaves an unchanged array or keyed object untouched', () => {
	const list: Record<string, unknown> = { repos: ['a/b', 'c/d'], language: 'zh' };
	assert.equal(applyProjectDraft(list, DEFAULTS, 'a/b', draft()), false);
	assert.deepEqual(list, { repos: ['a/b', 'c/d'], language: 'zh' });

	const objects: Record<string, unknown> = {
		repos: [{ repo: 'a/b', codingAgent: 'claude' }, { repo: 'c/d' }]
	};
	assert.equal(
		applyProjectDraft(objects, DEFAULTS, 'a/b', draft({ agent: 'claude' })),
		false
	);
	assert.deepEqual(objects.repos, [{ repo: 'a/b', codingAgent: 'claude' }, { repo: 'c/d' }]);

	const keyed: Record<string, unknown> = { repos: { 'a/b': {}, 'c/d': {} } };
	assert.equal(applyProjectDraft(keyed, DEFAULTS, 'a/b', draft()), false);
	assert.deepEqual(keyed.repos, { 'a/b': {}, 'c/d': {} });
});

test('applyProjectDraft grows a plain name list only when it writes an override', () => {
	const doc: Record<string, unknown> = { repos: ['a/b', 'c/d'] };
	applyProjectDraft(doc, DEFAULTS, 'c/d', draft({ agent: 'codex' }));
	assert.deepEqual(doc.repos, [{ repo: 'a/b' }, { repo: 'c/d', codingAgent: 'codex' }]);
});

test('applyProjectDraft ignores a repo that is no longer watched', () => {
	const doc: Record<string, unknown> = { repos: ['a/b'] };
	assert.equal(applyProjectDraft(doc, DEFAULTS, 'x/y', draft({ agent: 'claude' })), false);
	assert.deepEqual(doc.repos, ['a/b']);
});

test('releaseDefaults and releaseProblem reject unusable input', () => {
	assert.deepEqual(releaseDefaults({}), {
		enabled: false,
		intervalDays: 1,
		time: '09:00',
		vPrefix: true
	});
	assert.deepEqual(releaseDefaults({ release: { intervalDays: 0, time: '25:00', vPrefix: false } }), {
		enabled: false,
		intervalDays: 1,
		time: '09:00',
		vPrefix: false
	});
	assert.equal(releaseProblem(draft()), '');
	assert.equal(releaseProblem(draft({ releaseInterval: '0' })), 'settings.releaseIntervalInvalid');
	assert.equal(releaseProblem(draft({ releaseInterval: '1.5' })), 'settings.releaseIntervalInvalid');
	assert.equal(releaseProblem(draft({ releaseTime: '9:00' })), 'settings.releaseTimeInvalid');
});
