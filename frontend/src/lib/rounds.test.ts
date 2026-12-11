import assert from 'node:assert/strict';
import { test } from 'node:test';
import { parseRounds } from './rounds.ts';

test('parseRounds accepts the boundaries and trims text', () => {
	assert.equal(parseRounds('1'), 1);
	assert.equal(parseRounds(1), 1);
	assert.equal(parseRounds('20'), 20);
	assert.equal(parseRounds(' 3 '), 3);
	// A number input still hands the bound value over as a string.
	assert.equal(parseRounds('05'), 5);
});

test('parseRounds rejects zero, out-of-range, fractional and garbage values', () => {
	for (const value of ['0', '21', '-1', '1.5', '', ' ', 'abc', '3x', null, undefined, {}]) {
		assert.equal(parseRounds(value), null, String(value));
	}
	assert.equal(parseRounds(0), null);
	assert.equal(parseRounds(21), null);
	assert.equal(parseRounds(1.5), null);
});
