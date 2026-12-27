import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZEmptyState,
  ZField,
  ZGameGrid,
  ZGameTile,
  ZIcon,
  ZInput,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZSkeleton,
  ZToast,
  ZWizard,
  ZWizardActions,
  ZWizardStep,
  type ZWizardState,
} from 'zenit-ui';
import type { GameserverTemplate } from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { ServerApi } from '../../core/api/server-api';
import { GameserversApi } from './gameservers-api';
import { gameserversError } from './gameservers-errors';
import {
  createSettings,
  initialValues,
  settingLimits,
  validateName,
  validateSettings,
  validateVersion,
} from './gameservers-model';
import { GAMESERVERS_SETTINGS } from './gameservers-settings';
import { SettingsForm } from './settings-form';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Gameserver anlegen" (`/gameservers/new`): a three-step wizard (game,
 * server and name, settings from the template schema), then
 * CreateInstance; the detail page shows the install job.
 */
@Component({
  selector: 'app-gameserver-create',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    SettingsForm,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZEmptyState,
    ZField,
    ZGameGrid,
    ZGameTile,
    ZIcon,
    ZInput,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZSkeleton,
    ZWizard,
    ZWizardActions,
    ZWizardStep,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="A.titel" [sub]="A.untertitel" />
      <div class="z-cluster">
        <a zBtn="ghost" size="sm" routerLink="/gameservers"
          ><z-icon name="arrow_back" />{{ T.detail.zurueck }}</a
        >
      </div>

      @if (templates.error(); as err) {
        <z-alert status="danger" icon="error" [title]="A.vorlagenFehler">{{
          errorText(err)
        }}</z-alert>
      }
      @if (servers.error(); as err) {
        <z-alert status="danger" icon="error" [title]="A.serverFehler">{{
          errorText(err)
        }}</z-alert>
      }

      <z-panel [title]="A.titel" headingLevel="2">
        <z-wizard>
          <z-wizard-step
            [title]="A.schrittSpiel"
            [summary]="template()?.name ?? ''"
            [state]="stepState(1)"
            (edit)="step.set(1)"
          >
            @if (!templates.hasValue() && templates.isLoading()) {
              <div class="z-stack"><z-skeleton width="60%" /><z-skeleton width="40%" /></div>
            } @else if (templateList().length === 0) {
              <z-empty-state [title]="A.keineVorlagen" />
            } @else {
              <z-game-grid [attr.aria-label]="A.spielLegende">
                @for (t of templateList(); track t.id) {
                  <button
                    zGameTile
                    [title]="t.name"
                    [price]="t.minMemoryMb > 0 ? A.speicherHinweis(t.minMemoryMb) : ''"
                    [selected]="templateId() === t.id"
                    [attr.data-testid]="'game-' + t.id"
                    (click)="pick(t)"
                  ></button>
                }
              </z-game-grid>
              @if (template(); as t) {
                <p class="body-sm z-muted">{{ t.description }}</p>
              }
            }
            <a zWizardActions zBtn="ghost" routerLink="/gameservers">{{ A.abbrechen }}</a>
            <button
              zWizardActions
              zBtn="secondary"
              type="button"
              [disabled]="!template()"
              (click)="step.set(2)"
            >
              {{ A.weiter }}
            </button>
          </z-wizard-step>

          <z-wizard-step
            [title]="A.schrittZiel"
            [summary]="targetSummary()"
            [state]="stepState(2)"
            (edit)="step.set(2)"
          >
            <div class="z-stack">
              <z-field [label]="A.server" for="gs-create-server">
                <z-select>
                  <select id="gs-create-server" (change)="serverId.set($any($event.target).value)">
                    <option value="" [selected]="serverId() === ''">{{ A.serverWaehlen }}</option>
                    @for (s of serverList(); track s.id) {
                      <option [value]="s.id" [selected]="serverId() === s.id">{{ s.label }}</option>
                    }
                  </select>
                </z-select>
              </z-field>
              <z-field
                [label]="A.name"
                for="gs-create-name"
                [hint]="A.nameHinweis"
                [error]="nameTouched() ? nameError() : ''"
              >
                <input
                  zInput
                  mono
                  id="gs-create-name"
                  autocomplete="off"
                  spellcheck="false"
                  [invalid]="nameTouched() && !!nameError()"
                  [value]="name()"
                  (input)="name.set($any($event.target).value.trim())"
                  (blur)="nameTouched.set(true)"
                />
              </z-field>
              <z-field
                [label]="A.version"
                for="gs-create-version"
                [hint]="template()?.versionLabel ?? ''"
                [error]="versionError()"
              >
                <input
                  zInput
                  mono
                  id="gs-create-version"
                  autocomplete="off"
                  spellcheck="false"
                  [placeholder]="template()?.defaultVersion ?? ''"
                  [invalid]="!!versionError()"
                  [value]="version()"
                  (input)="version.set($any($event.target).value.trim())"
                />
              </z-field>
            </div>
            <button zWizardActions zBtn="ghost" type="button" (click)="step.set(1)">
              {{ A.zurueck }}
            </button>
            <button
              zWizardActions
              zBtn="secondary"
              type="button"
              [disabled]="!targetValid()"
              (click)="toSettings()"
            >
              {{ A.weiter }}
            </button>
          </z-wizard-step>

          <z-wizard-step
            [title]="A.schrittEinstellungen"
            [state]="stepState(3)"
            (edit)="step.set(3)"
          >
            @if (template(); as t) {
              <div class="z-stack">
                <app-gameserver-settings-form
                  [template]="t"
                  [values]="values()"
                  [errors]="shownErrors()"
                  idPrefix="gs-create"
                  (valuesChange)="values.set($event)"
                />
                <z-checkbox [(checked)]="start">{{ A.starten }}</z-checkbox>
                @if (createError(); as e) {
                  <z-alert status="danger" icon="error" [title]="A.fehler">{{ e }}</z-alert>
                }
              </div>
            }
            <button zWizardActions zBtn="ghost" type="button" (click)="step.set(2)">
              {{ A.zurueck }}
            </button>
            <button
              zWizardActions
              zBtn="primary"
              type="button"
              [loading]="creating()"
              (click)="create()"
            >
              {{ A.erstellen }}
            </button>
          </z-wizard-step>
        </z-wizard>
      </z-panel>
    </div>
  `,
})
export class GameserverCreate {
  private readonly api = inject(GameserversApi);
  private readonly serverApi = inject(ServerApi);
  private readonly router = inject(Router);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(GAMESERVERS_SETTINGS);

  protected readonly T = TEXTE.gameserver;
  protected readonly A = TEXTE.gameserver.anlegen;

  protected readonly step = signal(1);
  protected readonly templateId = signal('');
  protected readonly serverId = signal('');
  protected readonly name = signal('');
  protected readonly nameTouched = signal(false);
  protected readonly version = signal('');
  protected readonly values = signal<Record<string, string>>({});
  protected readonly start = signal(true);
  protected readonly submitted = signal(false);
  protected readonly creating = signal(false);
  protected readonly createError = signal('');

  protected readonly templates = resource({
    loader: ({ abortSignal }) => this.api.listTemplates(abortSignal),
  });
  protected readonly servers = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  protected readonly templateList = computed(() =>
    this.templates.hasValue() ? this.templates.value() : [],
  );
  protected readonly template = computed(() =>
    this.templateList().find((t) => t.id === this.templateId()),
  );
  protected readonly serverList = computed(() =>
    (this.servers.hasValue() ? this.servers.value() : [])
      .map((s) => ({ id: s.id, label: s.name || s.id }))
      .sort((a, b) => a.label.localeCompare(b.label)),
  );
  protected readonly nameError = computed(() => validateName(this.name(), this.settings));
  protected readonly versionError = computed(() => validateVersion(this.version(), this.settings));
  protected readonly targetValid = computed(
    () => this.serverId() !== '' && !this.nameError() && !this.versionError(),
  );
  protected readonly targetSummary = computed(() => {
    const server = this.serverList().find((s) => s.id === this.serverId());
    return server && this.name() ? this.A.zusammenfassungZiel(server.label, this.name()) : '';
  });
  private readonly errors = computed(() => {
    const t = this.template();
    return t ? validateSettings(t.settings, this.values(), settingLimits(this.settings)) : {};
  });
  protected readonly shownErrors = computed(() => (this.submitted() ? this.errors() : {}));

  protected stepState(n: number): ZWizardState {
    const s = this.step();
    return n < s ? 'done' : n === s ? 'current' : 'locked';
  }

  protected errorText(err: unknown): string {
    return gameserversError(err).message;
  }

  protected pick(t: GameserverTemplate): void {
    if (this.templateId() !== t.id) {
      this.templateId.set(t.id);
      this.values.set(initialValues(t));
      this.submitted.set(false);
    }
  }

  protected toSettings(): void {
    this.nameTouched.set(true);
    if (this.targetValid()) {
      this.step.set(3);
    }
  }

  async create(): Promise<void> {
    const t = this.template();
    this.submitted.set(true);
    if (!t || !this.targetValid() || Object.keys(this.errors()).length > 0) {
      return;
    }
    this.creating.set(true);
    this.createError.set('');
    try {
      const res = await this.api.create({
        serverId: this.serverId(),
        name: this.name(),
        templateId: t.id,
        gameVersion: this.version(),
        settings: createSettings(t, this.values()),
        start: this.start(),
      });
      this.toast.success(this.A.erstellt(this.name()));
      await this.router.navigate(['/gameservers', res.instance?.id ?? ''], {
        queryParams: res.jobId ? { auftrag: res.jobId } : {},
      });
    } catch (err) {
      const v = gameserversError(err);
      this.createError.set(v.detail ? `${v.message} (${v.detail})` : v.message);
    } finally {
      this.creating.set(false);
    }
  }
}
