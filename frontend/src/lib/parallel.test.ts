import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DEFAULT_IMPLEMENT_PARALLEL, parseParallel, parallelOrDefault } from './parallel.ts';

test('parseParallel accepts the bounds and trims text', () => {
	assert.equal(DEFAULT_IMPLEMENT_PARALLEL, 3);
	assert.equal(parseParallel('1'), 1);
	assert.equal(parseParallel(16), 16);
	assert.equal(parseParallel(' 3 '), 3);
	assert.equal(parseParallel('05'), 5);
});

test('parseParallel rejects out-of-range, fractional and garbage values', () => {
	for (const value of ['0', '17', '-1', '1.5', '', ' ', 'abc', '3x', null, undefined, {}]) {
		assert.equal(parseParallel(value), null, String(value));
	}
	assert.equal(parseParallel(0), null);
	assert.equal(parseParallel(17), null);
	assert.equal(parseParallel(1.5), null);
});

test('parallelOrDefault falls back for a hand-edited config', () => {
	assert.equal(parallelOrDefault('7', DEFAULT_IMPLEMENT_PARALLEL), 7);
	assert.equal(parallelOrDefault('0', DEFAULT_IMPLEMENT_PARALLEL), DEFAULT_IMPLEMENT_PARALLEL);
	assert.equal(parallelOrDefault('99', DEFAULT_IMPLEMENT_PARALLEL), DEFAULT_IMPLEMENT_PARALLEL);
	assert.equal(parallelOrDefault('', DEFAULT_IMPLEMENT_PARALLEL), DEFAULT_IMPLEMENT_PARALLEL);
	assert.equal(parallelOrDefault({}, DEFAULT_IMPLEMENT_PARALLEL), DEFAULT_IMPLEMENT_PARALLEL);
});
