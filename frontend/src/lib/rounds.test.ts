import assert from 'node:assert/strict';
import { test } from 'node:test';
import { parseRounds, roundsOrDefault } from './rounds.ts';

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

test('roundsOrDefault keeps valid values and falls back for hand-edited config', () => {
	assert.equal(roundsOrDefault('7', 3), 7);
	assert.equal(roundsOrDefault(20, 1), 20);
	// A value outside the form bounds must not freeze every settings save.
	assert.equal(roundsOrDefault('0', 3), 3);
	assert.equal(roundsOrDefault('30', 3), 3);
	assert.equal(roundsOrDefault('', 1), 1);
	assert.equal(roundsOrDefault('garbage', 1), 1);
	assert.equal(roundsOrDefault(null, 3), 3);
	assert.equal(roundsOrDefault({}, 1), 1);
});
