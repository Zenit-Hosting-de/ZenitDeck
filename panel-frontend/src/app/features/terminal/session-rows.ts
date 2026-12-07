import type { TerminalSession } from '../../../gen/zenitdeck/api/v1/terminal_pb';
import { formatBytes, formatDateTime, toDate } from '../../core/format';
import { formatClock } from './asciicast';
import { TEXTE } from '../../i18n/texte';

/** One row of the session table, formatted for display. */
export interface SessionRow {
  readonly id: string;
  readonly serverId: string;
  readonly serverName: string;
  readonly username: string;
  readonly loginUser: string;
  readonly clientIp: string;
  readonly startedText: string;
  readonly startedIso: string | null;
  readonly durationText: string;
  readonly running: boolean;
  /** End reason in words, plus the exit code when known. */
  readonly endText: string;
  readonly recordingText: string;
  readonly bytesText: string;
  readonly truncated: boolean;
  /** Accessible name of the replay link. */
  readonly replayLabel: string;
}

/** Formats sessions for the table; `now` is used for the duration of running sessions. */
export function sessionRows(
  sessions: readonly TerminalSession[],
  locale: string,
  now: Date,
): SessionRow[] {
  const S = TEXTE.terminal.sitzungen;
  return sessions.map((s) => {
    const started = toDate(s.startedAt);
    const ended = toDate(s.endedAt);
    const running = ended === undefined;
    const durationMs = started ? (ended ?? now).getTime() - started.getTime() : NaN;
    const reason = s.endReason ? (S.endeGruende[s.endReason] ?? s.endReason) : '';
    const exit = s.exitCode !== undefined ? S.exitCode(s.exitCode) : '';
    const startedText = started ? formatDateTime(started, locale) : S.keinWert;
    const serverName = s.serverName || s.serverId;
    return {
      id: s.id,
      serverId: s.serverId,
      serverName,
      username: s.username || s.userId,
      loginUser: s.loginUser || S.standardKonto,
      clientIp: s.clientIp || S.keinWert,
      startedText,
      startedIso: started?.toISOString() ?? null,
      durationText: Number.isFinite(durationMs) ? formatClock(durationMs / 1000) : S.keinWert,
      running,
      endText: running ? '' : [reason, exit].filter(Boolean).join(', ') || S.keinWert,
      recordingText: formatBytes(s.recordingBytes, locale),
      bytesText: S.bytes(formatBytes(s.inputBytes, locale), formatBytes(s.outputBytes, locale)),
      truncated: s.recordingTruncated,
      replayLabel: S.abspielenFuer(s.username || s.userId, serverName, startedText),
    };
  });
}
