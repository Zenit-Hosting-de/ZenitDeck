import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { sessionRows } from './session-rows';
import { testSession } from './testing';

const NOW = new Date('2026-12-07T13:00:00Z');

describe('sessionRows', () => {
  it.each([
    {
      name: 'finished with exit code',
      session: testSession(),
      want: {
        durationText: '5:30',
        running: false,
        endText: 'Shell beendet, Exit-Code 0',
        loginUser: 'root',
      },
    },
    {
      name: 'running session uses now',
      session: testSession({ endedAt: undefined, exitCode: undefined, endReason: '' }),
      want: { durationText: '1:00:00', running: true, endText: '' },
    },
    {
      name: 'unknown end reason stays raw, default account',
      session: testSession({ endReason: 'mystery', exitCode: undefined, loginUser: '' }),
      want: { endText: 'mystery', loginUser: 'Standard' },
    },
    {
      name: 'idle timeout',
      session: testSession({ endReason: 'idle_timeout', exitCode: undefined }),
      want: { endText: 'Inaktivität' },
    },
    {
      name: 'missing names fall back to ids',
      session: testSession({ serverName: '', username: '', clientIp: '' }),
      want: { serverName: 'srv-1', username: 'u1', clientIp: '–' },
    },
    {
      name: 'no start time',
      session: testSession({ startedAt: undefined }),
      want: { startedText: '–', durationText: '–', startedIso: null },
    },
  ])('$name', ({ session, want }) => {
    const [row] = sessionRows([session], 'de-DE', NOW);
    expect(row).toMatchObject(want);
  });

  it('formats sizes and the replay label', () => {
    const [row] = sessionRows(
      [testSession({ startedAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')) })],
      'de-DE',
      NOW,
    );
    expect(row.recordingText).toBe('8\u00a0KiB');
    expect(row.bytesText).toBe('Eingabe 120\u00a0B, Ausgabe 4\u00a0KiB');
    expect(row.truncated).toBe(false);
    expect(row.replayLabel).toMatch(
      /^Aufzeichnung von admin auf web-01 vom \d{2}\.12\.2026, \d{2}:00 abspielen$/,
    );
  });
});
