import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, resource, signal } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyAction,
  ZEmptyState,
  ZField,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSelect,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZToggle,
  ZTooltip,
} from 'zenit-ui';
import { ServerApi } from '../../core/api/server-api';
import { SessionStore } from '../../core/auth/session-store';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { accountsError } from '../accounts/accounts-errors';
import { accountPermissions } from '../accounts/accounts-permissions';
import { ClustersApi } from '../clusters/clusters-api';
import { JobProgress } from '../updates/job-progress';
import { AssignDialog, type AssignDialogData, type TargetOption } from './assign-dialog';
import { KeyDialog, type KeyDialogData } from './key-dialog';
import { toAssignmentRows, toKeyRows, type AssignmentRow, type KeyRow } from './key-model';
import { SshKeysApi, type AssignParams, type CreateKeyParams } from './ssh-keys-api';
import { SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "SSH-Schlüssel" (`/ssh-keys`): the central library of public keys
 * (name, owner, type, fingerprint, expiry badge, number of assignments),
 * their assignments to unix users on servers or logical clusters, and the
 * sync of a target. Adding keys, assigning, removing and syncing need the
 * admin role; started sync jobs open in the {@link JobProgress} view.
 */
@Component({
  selector: 'app-ssh-keys-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    JobProgress,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZField,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSelect,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZToggle,
    ZTooltip,
  ],
  templateUrl: './ssh-keys-page.html',
})
export class SshKeysPage {
  private readonly api = inject(SshKeysApi);
  private readonly serverApi = inject(ServerApi);
  private readonly clustersApi = inject(ClustersApi);
  private readonly store = inject(SessionStore);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(SSH_KEYS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.sshKeys;
  protected readonly can = computed(() => accountPermissions(this.store.user()?.role));
  protected readonly skeletonRows = [0, 1, 2];

  protected readonly includeExpired = signal(false);
  /** Key id the assignments are filtered by; empty = all. */
  protected readonly keyFilter = signal('');
  /** Job shown in the progress view. */
  protected readonly activeJob = signal<string | undefined>(undefined);
  protected readonly adding = signal(false);
  protected readonly assigning = signal(false);
  /** Key of the row an action is running for. */
  protected readonly busy = signal<string | undefined>(undefined);
  private readonly now = signal(new Date());

  protected readonly keys = resource({
    params: () => ({ includeExpired: this.includeExpired() }),
    loader: ({ params, abortSignal }) => this.api.listKeys(params.includeExpired, abortSignal),
  });

  protected readonly assignments = resource({
    params: () => ({ keyId: this.keyFilter() }),
    loader: ({ params, abortSignal }) => this.api.listAssignments(params.keyId, abortSignal),
  });

  protected readonly keyRows = computed(() =>
    this.keys.hasValue()
      ? toKeyRows(this.keys.value(), this.now(), this.settings.expiringSoonDays, this.locale)
      : [],
  );
  protected readonly assignmentRows = computed(() =>
    this.assignments.hasValue() ? toAssignmentRows(this.assignments.value(), this.locale) : [],
  );
  protected readonly keysError = computed(() => {
    const err = this.keys.error();
    return err ? accountsError(err) : undefined;
  });
  protected readonly assignmentsError = computed(() => {
    const err = this.assignments.error();
    return err ? accountsError(err) : undefined;
  });

  constructor() {
    onVisibleInterval(this.settings.refreshMs, () => this.reload(), {
      destroyRef: inject(DestroyRef),
    });
  }

  protected reload(): void {
    this.now.set(new Date());
    if (!this.keys.isLoading()) {
      this.keys.reload();
    }
    if (!this.assignments.isLoading()) {
      this.assignments.reload();
    }
  }

  protected filterBy(row: KeyRow): void {
    this.keyFilter.set(row.id);
  }

  /** Opens the add dialog and stores the key. */
  async addKey(): Promise<void> {
    const data: KeyDialogData = { currentUserId: this.store.user()?.id ?? '' };
    const ref = this.dialog.open<CreateKeyParams>(KeyDialog, { data });
    const params = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!params) {
      return;
    }
    this.adding.set(true);
    try {
      await this.stepUp.run(() => this.api.createKey(params));
      this.toast.success(TEXTE.sshKeys.angelegt(params.name));
      this.keys.reload();
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(this.detailed(err), { title: TEXTE.sshKeys.anlegenFehler });
      }
    } finally {
      this.adding.set(false);
    }
  }

  /** Deletes a key after the typed name; affected targets are synced by the panel. */
  async deleteKey(row: KeyRow): Promise<void> {
    const L = TEXTE.sshKeys.loeschen;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: L.titel(row.name),
        body: L.text,
        confirmLabel: L.bestaetigen,
        cancelLabel: L.abbrechen,
        danger: true,
        requireText: row.name,
        requireLabel: L.feld,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.busy.set(row.id);
    try {
      const jobs = await this.stepUp.run(() => this.api.deleteKey(row.id));
      this.toast.success(TEXTE.sshKeys.geloescht(row.name));
      if (jobs.length > 0) {
        this.activeJob.set(jobs[0]);
      }
      if (this.keyFilter() === row.id) {
        this.keyFilter.set('');
      }
      this.reload();
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(accountsError(err).message, { title: TEXTE.sshKeys.loeschenFehler });
      }
    } finally {
      this.busy.set(undefined);
    }
  }

  /** Opens the assign dialog (optionally for one key) and creates the assignment. */
  async assign(row?: KeyRow): Promise<void> {
    this.assigning.set(true);
    const [servers, clusters] = await Promise.all([this.loadServers(), this.loadClusters()]);
    this.assigning.set(false);
    const data: AssignDialogData = {
      keys: (this.keys.hasValue() ? this.keys.value() : []).filter((k) => !k.expired),
      keyId: row?.id,
      servers,
      clusters,
    };
    const ref = this.dialog.open<AssignParams>(AssignDialog, { data });
    const params = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!params) {
      return;
    }
    this.assigning.set(true);
    try {
      const jobId = await this.stepUp.run(() => this.api.assignKey(params));
      this.jobStarted(jobId, TEXTE.sshKeys.zugewiesen);
      this.reload();
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(this.detailed(err), { title: TEXTE.sshKeys.zuweisenFehler });
      }
    } finally {
      this.assigning.set(false);
    }
  }

  /** Removes an assignment after a confirmation. */
  async unassign(row: AssignmentRow): Promise<void> {
    const E = TEXTE.sshKeys.entfernen;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: E.titel(row.keyName, row.unixUser, row.targetName),
        body: E.text,
        confirmLabel: E.bestaetigen,
        cancelLabel: E.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.busy.set(row.key);
    try {
      const jobId = await this.stepUp.run(() =>
        this.api.unassignKey({
          keyId: row.keyId,
          target: row.target,
          unixUser: row.unixUser,
        }),
      );
      this.jobStarted(jobId, TEXTE.sshKeys.entfernt);
      this.reload();
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(accountsError(err).message, { title: TEXTE.sshKeys.entfernenFehler });
      }
    } finally {
      this.busy.set(undefined);
    }
  }

  /** Starts a sync of the assignment's target for its unix user. */
  async sync(row: AssignmentRow): Promise<void> {
    this.busy.set(row.key);
    try {
      const jobId = await this.stepUp.run(() => this.api.sync(row.target, [row.unixUser]));
      if (jobId) {
        this.activeJob.set(jobId);
        this.toast.success(TEXTE.sshKeys.abgleichGestartet);
      }
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(accountsError(err).message, { title: TEXTE.sshKeys.abgleichFehler });
      }
    } finally {
      this.busy.set(undefined);
    }
  }

  /** A watched sync job ended: reload keys and assignments. */
  protected jobFinished(): void {
    this.reload();
  }

  private jobStarted(jobId: string, message: string): void {
    if (jobId) {
      this.activeJob.set(jobId);
      this.toast.success(message);
    } else {
      this.toast.success(TEXTE.sshKeys.ohneAbgleich, { title: message });
    }
  }

  /** German sentence plus the panel's reason for rejected input (key validation). */
  private detailed(err: unknown): string {
    const view = accountsError(err);
    return (view.kind === 'invalid' || view.kind === 'conflict') && view.detail
      ? `${view.message} (${view.detail})`
      : view.message;
  }

  private async loadServers(): Promise<TargetOption[] | undefined> {
    try {
      const servers = await this.serverApi.listServers({});
      return servers
        .map((s) => ({ id: s.id, name: s.name }))
        .sort((a, b) => a.name.localeCompare(b.name));
    } catch {
      return undefined;
    }
  }

  private async loadClusters(): Promise<TargetOption[] | undefined> {
    try {
      const res = await this.clustersApi.listClusters();
      return res.clusters
        .map((c) => ({ id: c.id, name: c.name }))
        .sort((a, b) => a.name.localeCompare(b.name));
    } catch {
      return undefined;
    }
  }
}
