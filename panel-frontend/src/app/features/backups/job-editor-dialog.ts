import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZIcon,
  ZInput,
  ZSegment,
  ZSelect,
  ZToggle,
} from 'zenit-ui';
import type { BackupJob, BackupTarget } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { ServerApi } from '../../core/api/server-api';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { ClustersApi } from '../clusters/clusters-api';
import { BackupsApi, type JobSpecInit } from './backups-api';
import { backupsError, type BackupsErrorView } from './backups-errors';
import {
  defaultLabel,
  isValidCron,
  newSourceRow,
  presetKey,
  retentionError,
  rowsFromSources,
  rowsToSpecs,
  sourceRowError,
  sourcesError,
  type SourceRow,
} from './backups-model';
import { BACKUPS_SETTINGS, type RetentionSettings } from './backups-settings';
import { TEXTE } from '../../i18n/texte';

/** Data of the editor: the job to edit (undefined: new) and the targets. */
export interface JobEditorData {
  readonly job?: BackupJob;
  readonly targets: readonly BackupTarget[];
}

type RetentionKey = keyof RetentionSettings;

/**
 * Dialog "Backup-Job anlegen/bearbeiten": name, target, server or logical
 * cluster (optional role), sources (directories with include/exclude globs,
 * PostgreSQL/MySQL/MariaDB databases with write-only passwords), engine,
 * schedule editor (presets or a cron expression with time zone), retention
 * and the restore test schedule. Validates like the panel and closes with
 * the saved job.
 */
@Component({
  selector: 'app-backup-job-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZIcon,
    ZInput,
    ZSegment,
    ZSelect,
    ZToggle,
  ],
  template: `
    <z-dialog [title]="title">
      <form id="backup-job-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="E.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <h3 class="title-sm">{{ E.allgemein }}</h3>
        <z-field
          [label]="E.name"
          for="bj-name"
          [error]="show() && nameInvalid() ? E.ungueltig.name : ''"
        >
          <input
            zInput
            mono
            id="bj-name"
            autocomplete="off"
            [value]="name()"
            (input)="name.set(val($event))"
          />
        </z-field>
        <z-field [label]="E.beschreibung" for="bj-desc">
          <input
            zInput
            id="bj-desc"
            autocomplete="off"
            maxlength="1000"
            [value]="description()"
            (input)="description.set(val($event))"
          />
        </z-field>
        <z-field
          [label]="E.ziel"
          for="bj-target"
          [error]="show() && !targetId() ? E.ungueltig.ziel : ''"
        >
          <z-select>
            <select id="bj-target" [value]="targetId()" (change)="targetId.set(val($event))">
              <option value="">{{ E.zielWaehlen }}</option>
              @for (t of data.targets; track t.id) {
                <option [value]="t.id" [selected]="t.id === targetId()">
                  {{ t.name }} ({{ t.bucket }})
                </option>
              }
            </select>
          </z-select>
        </z-field>
        <z-segment [ariaLabel]="E.bereich" [options]="scopeOptions" [(value)]="scope" />
        @if (scope() === 'server') {
          <z-field
            [label]="E.server"
            for="bj-server"
            [error]="show() && !serverId() ? E.ungueltig.server : ''"
          >
            <z-select>
              <select id="bj-server" (change)="serverId.set(val($event))">
                <option value="">{{ E.serverWaehlen }}</option>
                @for (s of servers(); track s.id) {
                  <option [value]="s.id" [selected]="s.id === serverId()">{{ s.name }}</option>
                }
              </select>
            </z-select>
          </z-field>
        } @else {
          <z-field
            [label]="E.cluster"
            for="bj-cluster"
            [error]="show() && !clusterId() ? E.ungueltig.cluster : ''"
          >
            <z-select>
              <select id="bj-cluster" (change)="clusterId.set(val($event))">
                <option value="">{{ E.clusterWaehlen }}</option>
                @for (c of clusters(); track c.id) {
                  <option [value]="c.id" [selected]="c.id === clusterId()">{{ c.name }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <z-field
            [label]="E.rolle"
            for="bj-role"
            [error]="show() && roleInvalid() ? E.ungueltig.rolle : ''"
          >
            <input
              zInput
              mono
              id="bj-role"
              autocomplete="off"
              [value]="role()"
              (input)="role.set(val($event))"
            />
          </z-field>
        }
        <z-field [label]="E.engine" for="bj-engine" [hint]="E.engineHinweis">
          <z-select>
            <select id="bj-engine" (change)="engine.set(val($event))">
              @for (e of engines; track e) {
                <option [value]="e" [selected]="e === engine()">{{ E.engines[e] }}</option>
              }
            </select>
          </z-select>
        </z-field>

        <h3 class="title-sm">{{ E.quellen }}</h3>
        @if (rows().length === 0) {
          <p class="body-sm z-muted">{{ E.keineQuellen }}</p>
        }
        @for (row of rows(); track row.key; let i = $index) {
          <fieldset class="z-stack" [attr.data-testid]="'backup-source-' + i">
            <legend class="mono-sm">{{ row.label || placeholder(row) }}</legend>
            <z-field
              [label]="E.bezeichnung"
              [for]="'bs-label-' + row.key"
              [hint]="E.bezeichnungHinweis"
            >
              <input
                zInput
                mono
                [id]="'bs-label-' + row.key"
                autocomplete="off"
                [placeholder]="placeholder(row)"
                [value]="row.label"
                (input)="set(row, 'label', val($event))"
              />
            </z-field>
            @if (row.kind === 'directory') {
              <z-field [label]="E.pfad" [for]="'bs-path-' + row.key" [hint]="E.pfadHinweis">
                <input
                  zInput
                  mono
                  [id]="'bs-path-' + row.key"
                  autocomplete="off"
                  [value]="row.path"
                  (input)="set(row, 'path', val($event))"
                />
              </z-field>
              <z-field
                [label]="E.einschliessen"
                [for]="'bs-inc-' + row.key"
                [hint]="E.maskenHinweis"
              >
                <textarea
                  zInput
                  mono
                  rows="2"
                  [id]="'bs-inc-' + row.key"
                  [value]="row.include"
                  (input)="set(row, 'include', val($event))"
                ></textarea>
              </z-field>
              <z-field [label]="E.ausschliessen" [for]="'bs-exc-' + row.key">
                <textarea
                  zInput
                  mono
                  rows="2"
                  [id]="'bs-exc-' + row.key"
                  [value]="row.exclude"
                  (input)="set(row, 'exclude', val($event))"
                ></textarea>
              </z-field>
            } @else {
              <z-field [label]="E.datenbankTyp" [for]="'bs-type-' + row.key">
                <z-select>
                  <select
                    [id]="'bs-type-' + row.key"
                    (change)="set(row, 'dbType', dbTypeOf($event))"
                  >
                    @for (t of dbTypes; track t) {
                      <option [value]="t" [selected]="t === row.dbType">
                        {{ E.datenbankTypen[t] }}
                      </option>
                    }
                  </select>
                </z-select>
              </z-field>
              <z-field [label]="E.datenbankName" [for]="'bs-db-' + row.key">
                <input
                  zInput
                  mono
                  [id]="'bs-db-' + row.key"
                  autocomplete="off"
                  [value]="row.dbName"
                  (input)="set(row, 'dbName', val($event))"
                />
              </z-field>
              <z-field [label]="E.host" [for]="'bs-host-' + row.key">
                <input
                  zInput
                  mono
                  [id]="'bs-host-' + row.key"
                  autocomplete="off"
                  [value]="row.host"
                  (input)="set(row, 'host', val($event))"
                />
              </z-field>
              <z-field [label]="E.port" [for]="'bs-port-' + row.key">
                <input
                  zInput
                  mono
                  inputmode="numeric"
                  [id]="'bs-port-' + row.key"
                  autocomplete="off"
                  [value]="row.port"
                  (input)="set(row, 'port', val($event))"
                />
              </z-field>
              <z-field [label]="E.benutzer" [for]="'bs-user-' + row.key">
                <input
                  zInput
                  mono
                  [id]="'bs-user-' + row.key"
                  autocomplete="off"
                  [value]="row.username"
                  (input)="set(row, 'username', val($event))"
                />
              </z-field>
              <z-field
                [label]="E.passwort"
                [for]="'bs-pw-' + row.key"
                [hint]="row.hasPassword ? E.passwortGespeichert : E.passwortHinweis"
              >
                <input
                  zInput
                  type="password"
                  [id]="'bs-pw-' + row.key"
                  autocomplete="new-password"
                  [value]="row.password"
                  (input)="set(row, 'password', val($event))"
                />
              </z-field>
            }
            @if (show() && rowError(row); as msg) {
              <z-alert status="danger" icon="error">{{ msg }}</z-alert>
            }
            <button
              zBtn="ghost"
              size="sm"
              type="button"
              [attr.aria-label]="E.quelleEntfernen(row.label || placeholder(row))"
              (click)="removeRow(row)"
            >
              <z-icon name="delete" />{{ E.quelleEntfernenKurz }}
            </button>
          </fieldset>
        }
        <div class="z-row">
          <button zBtn="secondary" size="sm" type="button" (click)="addRow('directory')">
            <z-icon name="folder" />{{ E.quelleVerzeichnis }}
          </button>
          <button zBtn="secondary" size="sm" type="button" (click)="addRow('database')">
            <z-icon name="database" />{{ E.quelleDatenbank }}
          </button>
        </div>
        @if (show() && listError(); as msg) {
          <z-alert status="danger" icon="error">{{ msg }}</z-alert>
        }

        <h3 class="title-sm">{{ E.zeitplan }}</h3>
        <z-field [label]="E.zeitplanVorlage" for="bj-preset">
          <z-select>
            <select id="bj-preset" (change)="applyPreset(val($event), 'backup')">
              @for (p of settings.schedulePresets; track p.key) {
                <option [value]="p.key" [selected]="p.key === schedulePreset()">
                  {{ Z.presets[p.key] }}
                </option>
              }
              <option value="eigen" [selected]="schedulePreset() === 'eigen'">
                {{ Z.presets['eigen'] }}
              </option>
            </select>
          </z-select>
        </z-field>
        <z-field
          [label]="E.cron"
          for="bj-cron"
          [hint]="E.cronHinweis"
          [error]="show() && !cronOk() ? E.ungueltig.cron : ''"
        >
          <input
            zInput
            mono
            id="bj-cron"
            autocomplete="off"
            [value]="schedule()"
            (input)="schedule.set(val($event))"
          />
        </z-field>
        <z-field [label]="E.zeitzone" for="bj-tz">
          <z-select>
            <select id="bj-tz" (change)="timezone.set(val($event))">
              @for (tz of timezones(); track tz) {
                <option [value]="tz" [selected]="tz === timezone()">{{ tz }}</option>
              }
            </select>
          </z-select>
        </z-field>
        <z-toggle [(checked)]="enabled" ariaLabelledby="bj-enabled-label" />
        <span id="bj-enabled-label" class="body-sm">{{ E.aktiv }}</span>

        <h3 class="title-sm">{{ E.aufbewahrung }}</h3>
        <p class="caption z-subtle">{{ E.aufbewahrungHinweis }}</p>
        <div class="z-row">
          @for (k of retentionKeys; track k) {
            <z-field [label]="E.behalten[k]" [for]="'bj-ret-' + k">
              <input
                zInput
                mono
                inputmode="numeric"
                [id]="'bj-ret-' + k"
                [value]="retention()[k]"
                (input)="setRetention(k, val($event))"
              />
            </z-field>
          }
        </div>
        @if (show() && retentionMsg(); as msg) {
          <z-alert status="danger" icon="error">{{ msg }}</z-alert>
        }

        <h3 class="title-sm">{{ E.test }}</h3>
        <z-checkbox [(checked)]="testEnabled">{{ E.testAktiv }}</z-checkbox>
        <p class="caption z-subtle">{{ E.testHinweis }}</p>
        @if (testEnabled()) {
          <z-field [label]="E.testZeitplan" for="bj-test-preset">
            <z-select>
              <select id="bj-test-preset" (change)="applyPreset(val($event), 'test')">
                @for (p of settings.restoreTestPresets; track p.key) {
                  <option [value]="p.key" [selected]="p.key === testPreset()">
                    {{ Z.presets[p.key] }}
                  </option>
                }
                <option value="eigen" [selected]="testPreset() === 'eigen'">
                  {{ Z.presets['eigen'] }}
                </option>
              </select>
            </z-select>
          </z-field>
          <z-field
            [label]="E.cron"
            for="bj-test-cron"
            [error]="show() && !testCronOk() ? E.ungueltig.cron : ''"
          >
            <input
              zInput
              mono
              id="bj-test-cron"
              autocomplete="off"
              [value]="testSchedule()"
              (input)="testSchedule.set(val($event))"
            />
          </z-field>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="backup-job-form" [loading]="busy()">
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class JobEditorDialog {
  protected readonly data = inject<JobEditorData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<BackupJob>>(DialogRef);
  private readonly api = inject(BackupsApi);
  private readonly stepUp = inject(StepUp);
  private readonly serverApi = inject(ServerApi);
  private readonly clustersApi = inject(ClustersApi);
  protected readonly settings = inject(BACKUPS_SETTINGS);
  protected readonly T = TEXTE.backups;
  protected readonly E = TEXTE.backups.editor;
  protected readonly Z = TEXTE.backups.zeitplan;
  private readonly job = this.data.job;
  protected readonly title = this.job ? this.E.bearbeitenTitel(this.job.name) : this.E.neuTitel;
  protected readonly engines = ['auto', 'restic', 'builtin'];
  protected readonly dbTypes: readonly SourceRow['dbType'][] = ['postgres', 'mysql', 'mariadb'];

  protected dbTypeOf(e: Event): SourceRow['dbType'] {
    const v = (e.target as HTMLSelectElement).value;
    return this.dbTypes.find((t) => t === v) ?? 'postgres';
  }
  protected readonly retentionKeys: RetentionKey[] = [
    'keepLast',
    'keepDaily',
    'keepWeekly',
    'keepMonthly',
    'keepYearly',
  ];
  protected readonly scopeOptions = [
    { value: 'server', label: this.E.bereichOptionen['server'] },
    { value: 'cluster', label: this.E.bereichOptionen['cluster'] },
  ];

  protected readonly name = signal(this.job?.name ?? '');
  protected readonly description = signal(this.job?.description ?? '');
  protected readonly enabled = signal(this.job?.enabled ?? true);
  protected readonly targetId = signal(
    this.job?.targetId ?? (this.data.targets.length === 1 ? this.data.targets[0].id : ''),
  );
  protected readonly scope = signal(this.job?.clusterId ? 'cluster' : 'server');
  protected readonly serverId = signal(this.job?.serverId ?? '');
  protected readonly clusterId = signal(this.job?.clusterId ?? '');
  protected readonly role = signal(this.job?.clusterRole ?? '');
  protected readonly engine = signal(this.job?.engine || 'auto');
  protected readonly rows = signal<SourceRow[]>(
    this.job ? rowsFromSources(this.job.sources) : [newSourceRow('directory')],
  );
  protected readonly schedule = signal(
    this.job?.schedule ??
      this.settings.schedulePresets.find((p) => p.key === 'taeglich')?.cron ??
      '',
  );
  protected readonly timezone = signal(this.job?.timezone || this.settings.defaultTimezone);
  protected readonly retention = signal<RetentionSettings>(
    this.job?.retention
      ? {
          keepLast: this.job.retention.keepLast,
          keepDaily: this.job.retention.keepDaily,
          keepWeekly: this.job.retention.keepWeekly,
          keepMonthly: this.job.retention.keepMonthly,
          keepYearly: this.job.retention.keepYearly,
        }
      : { ...this.settings.defaultRetention },
  );
  protected readonly testEnabled = signal(this.job?.restoreTestEnabled ?? false);
  protected readonly testSchedule = signal(
    this.job?.restoreTestSchedule ?? this.settings.restoreTestPresets[1]?.cron ?? '',
  );
  protected readonly show = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<BackupsErrorView | undefined>(undefined);

  private readonly serverList = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });
  private readonly clusterList = resource({
    loader: ({ abortSignal }) => this.clustersApi.listClusters('', abortSignal),
  });
  protected readonly servers = computed(() =>
    this.serverList.hasValue() ? this.serverList.value() : [],
  );
  protected readonly clusters = computed(() =>
    this.clusterList.hasValue() ? this.clusterList.value().clusters : [],
  );
  protected readonly timezones = computed(() =>
    this.settings.timezones.includes(this.timezone())
      ? this.settings.timezones
      : [...this.settings.timezones, this.timezone()],
  );

  protected readonly nameInvalid = computed(
    () => !new RegExp(this.settings.namePattern).test(this.name()),
  );
  protected readonly roleInvalid = computed(
    () => this.role() !== '' && !new RegExp(this.settings.rolePattern).test(this.role()),
  );
  protected readonly cronOk = computed(() => isValidCron(this.schedule()));
  protected readonly testCronOk = computed(
    () => !this.testEnabled() || isValidCron(this.testSchedule()),
  );
  protected readonly schedulePreset = computed(() =>
    presetKey(this.schedule(), this.settings.schedulePresets),
  );
  protected readonly testPreset = computed(() =>
    presetKey(this.testSchedule(), this.settings.restoreTestPresets),
  );
  protected readonly listError = computed(() => sourcesError(this.rows(), this.settings));
  protected readonly retentionMsg = computed(() =>
    retentionError(this.retention(), this.settings.retentionMax),
  );
  protected readonly valid = computed(
    () =>
      !this.nameInvalid() &&
      this.targetId() !== '' &&
      (this.scope() === 'server'
        ? this.serverId() !== ''
        : this.clusterId() !== '' && !this.roleInvalid()) &&
      this.listError() === '' &&
      this.cronOk() &&
      this.testCronOk() &&
      this.retentionMsg() === '',
  );

  protected val(e: Event): string {
    return (e.target as HTMLInputElement).value;
  }

  protected placeholder(row: SourceRow): string {
    return defaultLabel(row);
  }

  protected rowError(row: SourceRow): string {
    return sourceRowError(row, this.settings);
  }

  protected set<K extends keyof SourceRow>(row: SourceRow, key: K, value: SourceRow[K]): void {
    row[key] = value;
    this.rows.update((r) => [...r]);
  }

  protected addRow(kind: SourceRow['kind']): void {
    this.rows.update((r) => [...r, newSourceRow(kind)]);
  }

  protected removeRow(row: SourceRow): void {
    this.rows.update((r) => r.filter((x) => x !== row));
  }

  protected setRetention(key: RetentionKey, raw: string): void {
    const n = raw.trim() === '' ? 0 : Number(raw);
    this.retention.update((r) => ({ ...r, [key]: n }));
  }

  protected applyPreset(key: string, which: 'backup' | 'test'): void {
    const presets =
      which === 'backup' ? this.settings.schedulePresets : this.settings.restoreTestPresets;
    const p = presets.find((x) => x.key === key);
    if (!p) {
      return;
    }
    (which === 'backup' ? this.schedule : this.testSchedule).set(p.cron);
  }

  /** The BackupJobSpec of the form. */
  spec(): JobSpecInit {
    const r = this.retention();
    return {
      name: this.name(),
      description: this.description(),
      enabled: this.enabled(),
      targetId: this.targetId(),
      serverId: this.scope() === 'server' ? this.serverId() : '',
      clusterId: this.scope() === 'cluster' ? this.clusterId() : '',
      clusterRole: this.scope() === 'cluster' ? this.role() : '',
      sources: rowsToSpecs(this.rows()),
      schedule: this.schedule().trim(),
      timezone: this.timezone(),
      retention: { ...r },
      engine: this.engine(),
      restoreTestEnabled: this.testEnabled(),
      restoreTestSchedule: this.testEnabled() ? this.testSchedule().trim() : '',
    };
  }

  async save(event: Event): Promise<void> {
    event.preventDefault();
    this.show.set(true);
    if (!this.valid()) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const job = this.job;
      const saved = job
        ? await this.stepUp.run(() => this.api.updateJob(job.id, job.version, this.spec()))
        : await this.api.createJob(this.spec());
      this.ref.close(saved);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.error.set(backupsError(err));
      }
    } finally {
      this.busy.set(false);
    }
  }
}
