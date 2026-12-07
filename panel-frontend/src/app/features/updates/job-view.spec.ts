import { JobEventKind, JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import {
  EVENT_PRIORITY,
  eventToLogEntry,
  isCancelable,
  isFinalState,
  jobKindText,
  jobStateView,
  toJobRows,
} from './job-view';
import { testEvent, testJob } from './testing';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { TEXTE } from '../../i18n/texte';

const Z = TEXTE.updates.auftragZustaende;
const NOW = new Date('2026-12-07T12:00:00Z');

describe('job states', () => {
  it.each([
    {
      state: JobState.QUEUED,
      runAt: undefined,
      text: Z.wartend,
      badge: 'neutral',
      final: false,
      cancel: true,
    },
    {
      state: JobState.QUEUED,
      runAt: new Date('2026-12-07T13:00:00Z'),
      text: Z.geplant,
      badge: 'info',
      final: false,
      cancel: true,
    },
    {
      state: JobState.QUEUED,
      runAt: new Date('2026-12-07T11:00:00Z'),
      text: Z.wartend,
      badge: 'neutral',
      final: false,
      cancel: true,
    },
    {
      state: JobState.RUNNING,
      runAt: undefined,
      text: Z.laeuft,
      badge: 'info',
      final: false,
      cancel: true,
    },
    {
      state: JobState.SUCCEEDED,
      runAt: undefined,
      text: Z.erfolgreich,
      badge: 'success',
      final: true,
      cancel: false,
    },
    {
      state: JobState.FAILED,
      runAt: undefined,
      text: Z.fehlgeschlagen,
      badge: 'danger',
      final: true,
      cancel: false,
    },
    {
      state: JobState.CANCELED,
      runAt: undefined,
      text: Z.abgebrochen,
      badge: 'warning',
      final: true,
      cancel: false,
    },
    {
      state: JobState.UNSPECIFIED,
      runAt: undefined,
      text: Z.unbekannt,
      badge: 'neutral',
      final: false,
      cancel: false,
    },
  ])('$state (runAt $runAt) -> $text', ({ state, runAt, text, badge, final, cancel }) => {
    expect(jobStateView(state, runAt, NOW)).toEqual({ text, badge, final });
    expect(isFinalState(state)).toBe(final);
    expect(isCancelable(state)).toBe(cancel);
  });
});

describe('jobKindText', () => {
  it.each([
    ['updates.refresh', 'Paketlisten aktualisieren'],
    ['updates.install', 'Updates installieren'],
    ['updates.reboot', 'Neustart'],
    ['rollout.stage', 'rollout.stage'],
  ])('%s', (kind, want) => {
    expect(jobKindText(kind)).toBe(want);
  });
});

describe('eventToLogEntry', () => {
  it.each([
    { name: 'log', event: testEvent(1), priority: EVENT_PRIORITY.log, message: 'line 1' },
    {
      name: 'progress with percent',
      event: testEvent(2, { kind: JobEventKind.PROGRESS, message: 'apt-get upgrade', percent: 40 }),
      priority: EVENT_PRIORITY.progress,
      message: 'apt-get upgrade (40 %)',
    },
    {
      name: 'progress without message',
      event: testEvent(3, { kind: JobEventKind.PROGRESS, message: '', percent: 70 }),
      priority: EVENT_PRIORITY.progress,
      message: '70 %',
    },
    {
      name: 'state running',
      event: testEvent(4, { kind: JobEventKind.STATE, state: JobState.RUNNING, message: '' }),
      priority: EVENT_PRIORITY.state,
      message: Z.laeuft,
    },
    {
      name: 'state failed',
      event: testEvent(5, {
        kind: JobEventKind.STATE,
        state: JobState.FAILED,
        message: 'dpkg error',
      }),
      priority: EVENT_PRIORITY.failed,
      message: 'dpkg error',
    },
    {
      name: 'state canceled',
      event: testEvent(6, { kind: JobEventKind.STATE, state: JobState.CANCELED, message: '' }),
      priority: EVENT_PRIORITY.canceled,
      message: Z.abgebrochen,
    },
  ])('$name', ({ event, priority, message }) => {
    const entry = eventToLogEntry(event);
    expect(entry.priority).toBe(priority);
    expect(entry.message).toBe(message);
    expect(entry.id).toBe(`seq-${event.seq}`);
    expect(entry.time?.toISOString()).toBe(`2026-12-07T12:00:0${event.seq}.000Z`);
  });

  it('names every pseudo priority', () => {
    for (const p of Object.values(EVENT_PRIORITY)) {
      expect(TEXTE.updates.ereignisArten[p]).not.toBe('');
    }
  });
});

describe('toJobRows', () => {
  it('formats a scheduled install', () => {
    const [row] = toJobRows(
      [
        testJob({
          kind: 'updates.install',
          state: JobState.QUEUED,
          runAt: timestampFromDate(new Date('2026-12-08T02:00:00Z')),
          lastMessage: 'waiting',
        }),
      ],
      NOW,
      'de-DE',
    );
    expect(row.kindText).toBe('Updates installieren');
    expect(row.state.text).toBe(Z.geplant);
    expect(row.startText).toMatch(/^08\.12\.2026, /);
    expect(row.message).toBe('waiting');
  });

  it('prefers the error as message', () => {
    const [row] = toJobRows(
      [testJob({ state: JobState.FAILED, error: 'boom', lastMessage: 'x' })],
      NOW,
      'de-DE',
    );
    expect(row.message).toBe('boom');
    expect(row.startText).toBe('–');
  });
});
