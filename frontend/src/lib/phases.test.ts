import assert from 'node:assert/strict';
import { test } from 'node:test';
import { isFinished, needsMe, phaseMeta } from './phases.ts';

// The daemon drops a reviewed PR's row when the PR is merged or closed, so the
// board keeps it in "needs me" until then: the review prompt still waits for a
// 👍 that fixes and merges the PR.
test('needsMe includes a reviewed pull request', () => {
	assert.equal(needsMe('reviewed'), true);
});

test('needsMe keeps the other approver decisions', () => {
	for (const phase of ['awaiting_approval', 'pr_open', 'blocked', 'reviewflagged']) {
		assert.equal(needsMe(phase), true, phase);
	}
});

test('needsMe excludes running and settled work', () => {
	for (const phase of ['', 'new', 'planning', 'implementing', 'merging', 'reviewing', 'done', 'cancelled', 'reviewfailed']) {
		assert.equal(needsMe(phase), false, phase);
	}
});

test('isFinished keeps a reviewed PR on the board', () => {
	assert.equal(isFinished('reviewed'), false);
	for (const phase of ['done', 'cancelled', 'reviewfailed']) {
		assert.equal(isFinished(phase), true, phase);
	}
});

test('a reviewed PR renders as waiting, not done', () => {
	assert.equal(phaseMeta('reviewed').cls, 'waiting');
});

// A 👍 turns the reviewed row into running work: it is neither another
// decision for the approver nor a finished row.
test('applying a review renders as working', () => {
	assert.equal(phaseMeta('reviewfixing').cls, 'working');
	assert.equal(needsMe('reviewfixing'), false);
	assert.equal(isFinished('reviewfixing'), false);
});
