import {test} from 'node:test';
import assert from 'node:assert/strict';
import {scheduledLocalTime, scheduledWindow} from './schedule.ts';

test('scheduled dates reject calendar overflow and invalid windows', () => {
  assert.throws(() => scheduledLocalTime('2027-02-30T12:00'), /does not exist/);
  assert.throws(() => scheduledLocalTime('2027-01-01'), /complete/);
  assert.throws(() => scheduledWindow('2027-01-01T10:00', '2027-01-01T09:00', 0), /end must be after/);
  assert.throws(() => scheduledWindow('2020-01-01T10:00', '2020-01-01T11:00'), /future/);
});

test('scheduled date conversion respects DST and rejects a missing local hour', () => {
  const previous = process.env.TZ;
  try {
    process.env.TZ = 'Europe/Stockholm';
    assert.throws(() => scheduledLocalTime('2027-03-28T02:30'), /does not exist/);
    assert.deepEqual(scheduledWindow('2027-03-28T01:30', '2027-03-28T03:30', 0), {starts_at: '2027-03-28T00:30:00.000Z', ends_at: '2027-03-28T01:30:00.000Z'});
  } finally {if (previous === undefined) delete process.env.TZ; else process.env.TZ = previous;}
});


test('scheduled dates reject repeated local hours instead of choosing an occurrence', () => {
  const previous = process.env.TZ;
  try {
    process.env.TZ = 'Europe/Stockholm';
    assert.throws(() => scheduledLocalTime('2027-10-31T02:30'), /occurs twice.*explicit UTC offset/);
    assert.equal(scheduledLocalTime('2027-10-31T03:30').toISOString(), '2027-10-31T02:30:00.000Z');
    process.env.TZ = 'America/New_York';
    assert.throws(() => scheduledLocalTime('2027-11-07T01:30'), /occurs twice/);
  } finally {if (previous === undefined) delete process.env.TZ; else process.env.TZ = previous;}
});
