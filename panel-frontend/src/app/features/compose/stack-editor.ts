import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  resource,
  signal,
  untracked,
} from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialog,
  ZField,
  ZIcon,
  ZInput,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZToast,
} from 'zenit-ui';
import type { ComposeDeployment, ComposeStack } from '../../../gen/zenitdeck/api/v1/containers_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { containersError } from '../containers/containers-errors';
import { ComposeApi } from './compose-api';
import { byteLength, envChange, storedEnvRows, validateEnv, type EnvRow } from './compose-model';
import { COMPOSE_SETTINGS } from './compose-settings';
import { DeleteStackDialog } from './delete-stack-dialog';
import { DeployDialog, type DeployDialogData } from './deploy-dialog';
import { DeploymentsTable } from './deployments-table';
import { EnvEditor } from './env-editor';
import { TEXTE } from '../../i18n/texte';

/**
 * Create (`/compose/new`) or edit (`/compose/:id`) a Compose stack: name,
 * description, the compose YAML in the code editor placeholder, environment
 * variables with a secret flag, target servers and the privileged override.
 * Admins save (UpdateStack with `expected_version` against lost updates),
 * deploy (dialog with job progress) and delete (name confirmation); other
 * roles see the stack read-only. Below: the deployments of the stack with
 * "stop" per server.
 */
@Component({
  selector: 'app-stack-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    DeploymentsTable,
    EnvEditor,
    PhCodeEditor,
    RouterLink,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZField,
    ZIcon,
    ZInput,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="title()" [sub]="T.seitenUntertitel" />
      <div>
        <a zBtn="ghost" size="sm" routerLink="/compose"
          ><z-icon name="arrow_back" />{{ E.zurueck }}</a
        >
      </div>

      @if (stack.error(); as err) {
        <z-alert status="danger" icon="error" [title]="E.ladeFehler">{{ errorText(err) }}</z-alert>
      } @else if (isEdit() && !loaded()) {
        <z-skeleton width="60%" [attr.aria-label]="E.laedt" />
      } @else {
        @if (!isAdmin()) {
          <z-alert status="info" icon="lock">{{ E.nurLesen }}</z-alert>
        }
        @if (conflict()) {
          <z-alert status="warning" icon="sync_problem">{{ E.konflikt }}</z-alert>
        }
        @if (canceled()) {
          <z-alert status="info" icon="info">{{ E.abgebrochen }}</z-alert>
        }
        @if (current()?.privileged) {
          <z-alert status="warning" icon="gpp_maybe" [title]="E.privilegiertGruende">
            <ul>
              @for (r of current()!.privilegedReasons; track r) {
                <li class="mono-sm">{{ r }}</li>
              }
            </ul>
          </z-alert>
        }

        <z-panel
          [title]="isEdit() ? E.version(current()?.version ?? 0) : E.neuTitel"
          headingLevel="2"
        >
          @if (isEdit() && isAdmin()) {
            <button
              zPanelActions
              zBtn="secondary"
              size="sm"
              type="button"
              (click)="deploy()"
              data-testid="stack-deploy"
            >
              <z-icon name="rocket_launch" />{{ E.ausrollen }}
            </button>
          }
          @if (isEdit() && isAdmin()) {
            <button zPanelActions zBtn="ghost" size="sm" type="button" (click)="remove()">
              <z-icon name="delete" />{{ E.loeschen }}
            </button>
          }
          <form id="stack-form" class="z-stack" novalidate (submit)="save($event)">
            <z-field [label]="E.name" for="stack-name" [hint]="E.nameHinweis" [error]="nameError()">
              <input
                zInput
                mono
                id="stack-name"
                autocomplete="off"
                spellcheck="false"
                [readOnly]="isEdit() || !isAdmin()"
                [value]="name()"
                (input)="name.set($any($event.target).value)"
              />
            </z-field>
            <z-field [label]="E.beschreibung" for="stack-description" [error]="descriptionError()">
              <input
                zInput
                id="stack-description"
                autocomplete="off"
                [readOnly]="!isAdmin()"
                [value]="description()"
                (input)="description.set($any($event.target).value)"
              />
            </z-field>
            <app-ph-code-editor
              language="yaml"
              [label]="E.yaml"
              [hint]="E.yamlHinweis"
              [error]="yamlError()"
              [rows]="settings.editorRows"
              [readonly]="!isAdmin()"
              [maxLength]="settings.maxComposeBytes"
              [statusText]="E.yamlStatus"
              [(value)]="yaml"
            />
            <app-compose-env-editor
              [(rows)]="env"
              [validation]="envValidation()"
              [readonly]="!isAdmin()"
            />

            <fieldset class="z-stack stack__targets">
              <legend class="title-sm">{{ E.zielserver }}</legend>
              <span class="caption z-subtle">{{ E.zielserverHinweis }}</span>
              @for (s of servers(); track s.id) {
                <z-checkbox
                  [disabled]="!isAdmin()"
                  [checked]="targets().has(s.id)"
                  (checkedChange)="toggleTarget(s.id, $event)"
                >
                  {{ s.name }}
                </z-checkbox>
              }
            </fieldset>

            <z-checkbox [disabled]="!isAdmin()" [(checked)]="allowPrivileged">{{
              E.privilegiert
            }}</z-checkbox>
            <span class="caption z-subtle">{{ E.privilegiertHinweis }}</span>

            @if (isAdmin()) {
              <div>
                <button zBtn="primary" type="submit" [loading]="saving()" [disabled]="!valid()">
                  <z-icon name="save" />{{ isEdit() ? E.speichern : E.anlegen }}
                </button>
              </div>
            }
          </form>
        </z-panel>

        @if (isEdit()) {
          <z-panel [title]="TD.tabelle" headingLevel="2" [busy]="deployments.isLoading()">
            <button
              zPanelActions
              zBtn="ghost"
              iconOnly
              size="sm"
              type="button"
              [attr.aria-label]="T.stacks.aktualisieren"
              (click)="deployments.reload()"
            >
              <z-icon name="refresh" />
            </button>
            <app-compose-deployments
              [deployments]="deploymentList()"
              [serverNames]="serverNames()"
              [stackVersions]="versions()"
              [showStack]="false"
              [canStop]="isAdmin()"
              [busy]="stopping()"
              (stop)="stop($event)"
            />
          </z-panel>
        }
      }
    </div>
  `,
  styles: `
    .stack__targets {
      border: 0;
      padding: 0;
      margin: 0;
      gap: var(--space-2);
    }
  `,
})
export class StackEditor {
  /** Stack id from the route; empty on `/compose/new`. */
  readonly id = input('');

  private readonly api = inject(ComposeApi);
  private readonly serverApi = inject(ServerApi);
  private readonly stepUp = inject(StepUp);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly settings = inject(COMPOSE_SETTINGS);
  protected readonly isAdmin = inject(Session).isAdmin;

  protected readonly T = TEXTE.compose;
  protected readonly E = TEXTE.compose.editor;
  protected readonly TD = TEXTE.compose.deployments;
  private readonly namePattern = new RegExp(this.settings.stackNamePattern);
  private readonly envLimits = {
    keyPattern: new RegExp(this.settings.envKeyPattern),
    maxVars: this.settings.maxEnvVars,
    maxValueBytes: this.settings.maxEnvValueBytes,
  };

  protected readonly isEdit = computed(() => this.id() !== '');

  // Form state
  protected readonly name = signal('');
  protected readonly description = signal('');
  protected readonly yaml = signal('');
  protected readonly env = signal<EnvRow[]>([]);
  protected readonly targets = signal<ReadonlySet<string>>(new Set());
  protected readonly allowPrivileged = signal(false);
  protected readonly saving = signal(false);
  protected readonly conflict = signal(false);
  protected readonly canceled = signal(false);
  protected readonly stopping = signal<string | undefined>(undefined);
  /** The stack as last loaded or saved. */
  protected readonly current = signal<ComposeStack | undefined>(undefined);
  protected readonly loaded = signal(false);

  protected readonly stack = resource({
    params: () => (this.isEdit() ? { id: this.id() } : undefined),
    loader: ({ params, abortSignal }) => this.api.getStack(params.id, abortSignal),
  });
  protected readonly deployments = resource({
    params: () => (this.isEdit() ? { id: this.id() } : undefined),
    loader: ({ params, abortSignal }) =>
      this.api.listDeployments({ stackId: params.id }, abortSignal),
  });
  private readonly serverList = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  protected readonly servers = computed(() =>
    (this.serverList.hasValue() ? this.serverList.value() : [])
      .map((s) => ({ id: s.id, name: s.name || s.id }))
      .sort((a, b) => a.name.localeCompare(b.name)),
  );
  protected readonly serverNames = computed(
    () => new Map(this.servers().map((s) => [s.id, s.name])),
  );
  protected readonly deploymentList = computed<ComposeDeployment[]>(() => {
    if (this.deployments.hasValue()) {
      return this.deployments.value();
    }
    return this.stack.hasValue() ? this.stack.value().deployments : [];
  });
  protected readonly versions = computed(() => {
    const s = this.current();
    return new Map(s ? [[s.id, s.version]] : []);
  });

  protected readonly title = computed(() =>
    this.isEdit() ? this.E.titel(this.current()?.name ?? this.id()) : this.E.neuTitel,
  );

  protected readonly nameError = computed(() => {
    const n = this.name();
    return !this.isEdit() && n !== '' && !this.namePattern.test(n) ? this.E.nameUngueltig : '';
  });
  protected readonly descriptionError = computed(() =>
    this.description().length > this.settings.maxDescriptionLength
      ? this.E.beschreibungZuLang(this.settings.maxDescriptionLength)
      : '',
  );
  protected readonly yamlError = computed(() => {
    const y = this.yaml();
    if (byteLength(y) > this.settings.maxComposeBytes) {
      return this.E.yamlZuGross(formatBytes(this.settings.maxComposeBytes, this.locale));
    }
    return '';
  });
  protected readonly envValidation = computed(() => validateEnv(this.env(), this.envLimits));
  protected readonly valid = computed(
    () =>
      (this.isEdit() || this.namePattern.test(this.name())) &&
      this.yaml().trim() !== '' &&
      !this.descriptionError() &&
      !this.yamlError() &&
      this.envValidation().valid,
  );

  constructor() {
    // Fill the form once the stack is loaded (not on later reloads of other resources).
    effect(() => {
      if (this.stack.hasValue()) {
        const s = this.stack.value().stack;
        if (s) {
          untracked(() => this.fill(s));
        }
      }
    });
  }

  private fill(s: ComposeStack): void {
    this.current.set(s);
    this.name.set(s.name);
    this.description.set(s.description);
    this.yaml.set(s.composeYaml);
    this.env.set(storedEnvRows(s.envKeys));
    this.targets.set(new Set(s.targetServerIds));
    this.allowPrivileged.set(s.privileged);
    this.conflict.set(false);
    this.loaded.set(true);
  }

  protected errorText(err: unknown): string {
    return containersError(err).message;
  }

  protected toggleTarget(id: string, on: boolean): void {
    this.targets.update((t) => {
      const next = new Set(t);
      if (on) {
        next.add(id);
      } else {
        next.delete(id);
      }
      return next;
    });
  }

  /** Creates or updates the stack (through StepUp: privileged stacks need a fresh second factor). */
  async save(event?: Event): Promise<void> {
    event?.preventDefault();
    if (!this.valid() || this.saving() || !this.isAdmin()) {
      return;
    }
    this.saving.set(true);
    this.canceled.set(false);
    this.conflict.set(false);
    const change = envChange(this.env());
    const targets = [...this.targets()].sort();
    try {
      if (this.isEdit()) {
        const cur = this.current();
        const s = await this.stepUp.run(() =>
          this.api.updateStack({
            id: this.id(),
            expectedVersion: cur?.version ?? 0,
            description: this.description(),
            composeYaml: this.yaml(),
            env: change.env,
            removeEnvKeys: change.removeKeys,
            targetServerIds: targets,
            allowPrivileged: this.allowPrivileged(),
          }),
        );
        if (s) {
          this.fill(s);
        }
        this.toast.success(this.E.gespeichertToast(this.name()));
      } else {
        const s = await this.stepUp.run(() =>
          this.api.createStack({
            name: this.name(),
            description: this.description(),
            composeYaml: this.yaml(),
            env: change.env,
            targetServerIds: targets,
            allowPrivileged: this.allowPrivileged(),
          }),
        );
        this.toast.success(this.E.angelegtToast(this.name()));
        if (s) {
          await this.router.navigate(['/compose', s.id]);
        }
      }
    } catch (err) {
      if (err instanceof StepUpCanceledError) {
        this.canceled.set(true);
        return;
      }
      const v = containersError(err);
      if (v.kind === 'conflict') {
        this.conflict.set(true);
      }
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message, {
        title: this.E.speichernFehler,
      });
    } finally {
      this.saving.set(false);
    }
  }

  /** Opens the deploy dialog; reloads the deployments afterwards. */
  async deploy(): Promise<void> {
    const s = this.current();
    if (!s) {
      return;
    }
    const data: DeployDialogData = {
      stackId: s.id,
      name: s.name,
      privileged: s.privileged,
      targetServerIds: s.targetServerIds,
      servers: this.servers(),
    };
    const ref = this.dialog.open<boolean>(DeployDialog, { data });
    await firstValueFrom(ref.closed, { defaultValue: false });
    this.deployments.reload();
  }

  /** Deletes the stack after the name confirmation. */
  async remove(): Promise<void> {
    const s = this.current();
    if (!s) {
      return;
    }
    const ref = this.dialog.open<string>(DeleteStackDialog, { data: { name: s.name } });
    const confirmName = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!confirmName) {
      return;
    }
    try {
      await this.stepUp.run(() => this.api.deleteStack(s.id, confirmName));
      this.toast.success(TEXTE.compose.loeschen.geloescht(s.name));
      await this.router.navigate(['/compose']);
    } catch (err) {
      if (err instanceof StepUpCanceledError) {
        this.canceled.set(true);
        return;
      }
      this.toast.error(containersError(err).message, {
        title: TEXTE.compose.loeschen.fehler(s.name),
      });
    }
  }

  /** Stops the stack on one server ("compose down") after a confirmation. */
  async stop(d: ComposeDeployment): Promise<void> {
    const server = this.serverNames().get(d.serverId) ?? d.serverId;
    const stack = d.stackName || this.name();
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.TD.stoppenTitel(stack, server),
        body: this.TD.stoppenText,
        confirmLabel: this.TD.stoppenKnopf,
        cancelLabel: this.TD.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!ok) {
      return;
    }
    this.stopping.set(d.id);
    try {
      await this.api.stop(d.stackId, d.serverId);
      this.toast.success(this.TD.gestoppt(stack, server));
      this.deployments.reload();
    } catch (err) {
      const v = containersError(err);
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message, {
        title: this.TD.stoppenFehler(stack),
      });
    } finally {
      this.stopping.set(undefined);
    }
  }
}
