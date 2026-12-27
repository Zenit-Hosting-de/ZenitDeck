import { DialogRef } from '@angular/cdk/dialog';
import { NgTemplateOutlet } from '@angular/common';
import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import { apply, form, FormField, maxLength, submit } from '@angular/forms/signals';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
  ZTabGroup,
  ZTabPanel,
  ZToast,
} from 'zenit-ui';
import type { CreateEnrollTokenResponse, Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { errorMessage } from '../../core/api/errors';
import { ServerApi } from '../../core/api/server-api';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { statusView } from '../../core/server-status';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { TEXTE } from '../../i18n/texte';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { fieldError } from '../../shared/forms';
import { LabelEditor } from '../../shared/label-editor/label-editor';
import { labelRowsSchema } from '../../shared/label-editor/label-schema';
import { rowsToLabels, type LabelRow } from '../../shared/label-editor/labels';

/** Form model of the dialog. The lifetime is a string because it binds to a native select. */
export interface EnrollModel {
  name: string;
  labels: LabelRow[];
  ttlSeconds: string;
}

/** The verified install path of a created token (SECURITY.md 4.10, docs/RELEASES.md). */
export interface VerifiedInstall {
  /** "sha256:<hex>" of the release key install.sh verifies the agent with; may be empty. */
  readonly fingerprint: string;
  /** Download, show key, run with the token in the environment; may be empty. */
  readonly command: string;
}

/**
 * The verified install path of `token`, or `undefined` when the panel has no
 * release key configured (both fields empty).
 */
export function verifiedInstall(token: CreateEnrollTokenResponse): VerifiedInstall | undefined {
  const fingerprint = token.releaseKeyFingerprint.trim();
  const command = token.verifiedInstallCommand.trim();
  return fingerprint || command ? { fingerprint, command } : undefined;
}

/** What the dialog knows about the registration once the token exists. */
export type RegistrationState = 'waiting' | 'registered' | 'expired';

/**
 * Picks the server that registered with the new token: a server whose id was
 * not in `known` (the list at token creation). A server with exactly the
 * requested name wins; the panel may add a suffix to a taken name, so
 * otherwise the most recently created new server is taken.
 */
export function findRegistered(
  servers: readonly Server[],
  known: ReadonlySet<string>,
  requestedName: string,
): Server | undefined {
  const fresh = servers.filter((s) => !known.has(s.id));
  const named = requestedName ? fresh.find((s) => s.name === requestedName) : undefined;
  if (named) {
    return named;
  }
  const created = (s: Server) => toDate(s.createdAt)?.getTime() ?? 0;
  return [...fresh].sort((a, b) => created(b) - created(a))[0];
}

/**
 * "Add server" dialog: name (optional), labels and token lifetime; after
 * creation it shows the one-time install command with a copy action and the
 * expiry. When the panel has a release key, a second tab "Geprüfte
 * Installation" shows the verified install commands and the release key
 * fingerprint to compare with an independent source; without one a warning
 * says that no release key is configured. While the token is valid it polls ListServers in the interval of
 * `enrollRegistrationPollMs` and reports in a polite live region whether the
 * new server has registered (with its status and a link to it) or whether
 * the token expired unused. Polling stops when the token expires or the
 * dialog closes. Closes with `true` once a token was created.
 */
@Component({
  selector: 'app-enroll-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    LabelEditor,
    NgTemplateOutlet,
    PhCodeBlock,
    ZAlert,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    RouterLink,
    ZAlertAction,
    ZBadge,
    ZSelect,
    ZTabGroup,
    ZTabPanel,
  ],
  templateUrl: './enroll-dialog.html',
  styleUrl: './enroll-dialog.scss',
})
export class EnrollDialog {
  private readonly ref = inject<DialogRef<boolean>>(DialogRef);
  private readonly api = inject(ServerApi);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(APP_SETTINGS);

  protected readonly T = TEXTE.enroll;
  protected readonly fieldError = fieldError;

  protected readonly ttlOptions = this.settings.enrollTokenTtlOptionsSeconds.map((seconds) => ({
    value: String(seconds),
    label: TEXTE.enroll.ttl(seconds),
  }));

  protected readonly model = signal<EnrollModel>({
    name: '',
    labels: [],
    ttlSeconds: String(this.settings.enrollTokenDefaultTtlSeconds),
  });
  protected readonly enrollForm = form(this.model, (p) => {
    maxLength(p.name, this.settings.serverNameMaxLength, {
      message: TEXTE.labels.zuLang(this.settings.serverNameMaxLength),
    });
    apply(p.labels, labelRowsSchema(this.settings));
  });

  protected readonly busy = signal(false);
  protected readonly error = signal('');
  protected readonly token = signal<CreateEnrollTokenResponse | undefined>(undefined);
  private readonly expiresAt = computed(() => toDate(this.token()?.expiresAt));
  /** Verified install path of the created token; `undefined` without a release key. */
  protected readonly verified = computed(() => {
    const token = this.token();
    return token ? verifiedInstall(token) : undefined;
  });
  /** Active tab of the install commands ("schnell" or "geprueft"). */
  protected readonly installTab = signal('schnell');

  /** Current time, advanced with every poll so the remaining validity follows. */
  private readonly now = signal(new Date());
  /** Counter of the poll timer; every step loads the server list again. */
  private readonly tick = signal(0);
  private stopTimer: (() => void) | undefined;
  private destroyed = false;
  /** Server ids that existed when the token was created; `undefined` until a list was loaded. */
  private known: ReadonlySet<string> | undefined;
  /** Name requested for the new server, trimmed; empty means the hostname. */
  private requestedName = '';

  /** The server that registered with the token, refreshed by every poll. */
  protected readonly registered = signal<Server | undefined>(undefined);

  private readonly expired = computed(() => {
    const expiresAt = this.expiresAt();
    return expiresAt !== undefined && this.now().getTime() >= expiresAt.getTime();
  });

  /** Asks the panel for the server list while the token is valid. */
  protected readonly poll = resource({
    params: () => (this.token() && !this.expired() ? { tick: this.tick() } : undefined),
    loader: async ({ abortSignal }) => {
      const servers = await this.api.listServers({}, abortSignal);
      if (this.destroyed || abortSignal.aborted) {
        return servers.length;
      }
      this.track(servers);
      return servers.length;
    },
  });

  protected readonly state = computed<RegistrationState>(() => {
    if (this.registered()) {
      return 'registered';
    }
    return this.expired() ? 'expired' : 'waiting';
  });

  /** Status badge of the registered server. */
  protected readonly registeredStatus = computed(() => {
    const server = this.registered();
    return server ? statusView(server.status) : undefined;
  });

  /** "Das Token läuft in 59 Minuten ab." while waiting. */
  protected readonly remaining = computed(() => {
    const expiresAt = this.expiresAt();
    return expiresAt
      ? TEXTE.enroll.wartetText(formatRelative(expiresAt, this.now(), this.settings.locale))
      : '';
  });

  /** "Gültig bis 07.12.2026, 15:55 (in 1 Stunde)." */
  protected readonly expiry = computed(() => {
    const expiresAt = this.expiresAt();
    if (!expiresAt) {
      return '';
    }
    const locale = this.settings.locale;
    return TEXTE.enroll.gueltigBis(
      formatDateTime(expiresAt, locale),
      formatRelative(expiresAt, this.now(), locale),
    );
  });

  constructor() {
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.stopPolling();
    });
  }

  /** Validates the form and requests the token. */
  protected create(event: Event): void {
    event.preventDefault();
    void submit(this.enrollForm, async () => {
      this.busy.set(true);
      this.error.set('');
      try {
        const { name, labels, ttlSeconds } = this.model();
        this.requestedName = name.trim();
        // The snapshot is optional: without it the first poll becomes the baseline.
        const [snapshot, token] = await Promise.all([
          this.api.listServers({}).catch(() => undefined),
          this.api.createEnrollToken({
            name: this.requestedName,
            labels: rowsToLabels(labels),
            ttlSeconds: Number(ttlSeconds),
          }),
        ]);
        if (this.destroyed) {
          return;
        }
        this.known = snapshot ? new Set(snapshot.map((s) => s.id)) : undefined;
        this.now.set(new Date());
        this.token.set(token);
        this.startPolling();
      } catch (err) {
        if (!this.destroyed) {
          this.error.set(errorMessage(err));
        }
      } finally {
        if (!this.destroyed) {
          this.busy.set(false);
        }
      }
    });
  }

  /** Updates the registered server from a fresh server list. */
  private track(servers: readonly Server[]): void {
    if (this.destroyed) {
      return;
    }
    const current = this.registered();
    if (current) {
      const fresh = servers.find((s) => s.id === current.id);
      if (fresh) {
        this.registered.set(fresh);
      }
      return;
    }
    if (!this.known) {
      this.known = new Set(servers.map((s) => s.id));
      return;
    }
    const found = findRegistered(servers, this.known, this.requestedName);
    if (found) {
      this.registered.set(found);
    }
  }

  private startPolling(): void {
    this.stopPolling();
    if (this.destroyed || this.expired()) {
      return;
    }
    this.stopTimer = onVisibleInterval(
      this.settings.enrollRegistrationPollMs,
      () => {
        if (this.destroyed || this.expired()) {
          this.stopPolling();
          return;
        }
        this.now.set(new Date());
        if (this.expired()) {
          this.stopPolling();
          return;
        }
        this.tick.update((n) => n + 1);
      },
      { refreshOnVisible: true },
    );
  }

  private stopPolling(): void {
    this.stopTimer?.();
    this.stopTimer = undefined;
  }

  protected copied(): void {
    this.toast.success(TEXTE.enroll.kopiert);
  }

  protected copyFailed(): void {
    this.toast.error(TEXTE.enroll.kopierenFehler);
  }

  protected close(): void {
    this.destroyed = true;
    this.stopPolling();
    this.ref.close(this.token() !== undefined);
  }
}
