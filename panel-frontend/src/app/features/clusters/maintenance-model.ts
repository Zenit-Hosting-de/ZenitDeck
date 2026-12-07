import { TEXTE } from '../../i18n/texte';

const W = TEXTE.cluster.wartung;

/** Formats a date as the value of an `<input type="datetime-local">` (local time, minutes). */
export function toLocalInput(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

/** Parses the value of a datetime-local input; `undefined` if it is not a valid date. */
export function fromLocalInput(value: string): Date | undefined {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/.exec(value.trim());
  if (!m) {
    return undefined;
  }
  const [year, month, day, hour, minute] = m.slice(1).map(Number);
  const date = new Date(year, month - 1, day, hour, minute);
  return date.getMonth() === month - 1 && date.getDate() === day ? date : undefined;
}

/** Error of the end of a maintenance window; `undefined` if valid. */
export function untilError(value: string, now: Date, maxDays: number): string | undefined {
  if (value.trim() === '') {
    return W.endeFehlt;
  }
  const date = fromLocalInput(value);
  if (!date) {
    return W.endeFehlt;
  }
  if (date <= now) {
    return W.endeVergangen;
  }
  return date.getTime() - now.getTime() > maxDays * 86_400_000 ? W.endeZuWeit(maxDays) : undefined;
}

/** Error of the reason; `undefined` if valid. */
export function reasonError(value: string, maxLength: number): string | undefined {
  const v = value.trim();
  if (v === '') {
    return W.grundFehlt;
  }
  if ([...v].length > maxLength) {
    return W.grundZuLang(maxLength);
  }
  // eslint-disable-next-line no-control-regex
  return /[\u0000-\u0008\u000b-\u001f\u007f]/.test(v) ? W.grundFehlt : undefined;
}
