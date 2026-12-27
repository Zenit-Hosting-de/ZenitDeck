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
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZDisclosure,
  ZField,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSelect,
  ZSkeleton,
  ZSpecList,
  ZTable,
  ZTableContainer,
  ZToast,
  type ZSpecItem,
} from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  FirewallApplyState,
  type ApplyFirewallResponse,
  type FirewallApply,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { ServerApi } from '../../core/api/server-api';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { StepUp } from '../../shared/step-up/step-up';
import { ApplyDialog, type ApplyDialogData } from './apply-dialog';
import { ApplyStatus } from './apply-status';
import { FirewallApi, type FirewallSource } from './firewall-api';
import { firewallError, type FirewallErrorView } from './firewall-errors';
import {
  applyStateView,
  draftError,
  sameDraft,
  toApiRuleset,
  toDraft,
  toWarningViews,
  type Draft,
} from './firewall-model';
import { FIREWALL_SETTINGS } from './firewall-settings';
import { PlanView } from './plan-view';
import { RulesetEditor } from './ruleset-editor';
import { TEXTE } from '../../i18n/texte';

/**
 * "Firewall" tab of the server detail page.
 *
 * Shows the backend reported by the agent (nftables, ufw, firewalld) with its
 * state, the default policies and the managed rules, the rules ZenitDeck
 * does not manage (read-only, folded away) and the recent applies. Operators
 * and admins edit a local draft (add, edit, delete, reorder, load a
 * template), create a plan (rendered native diff, lockout warnings) and apply
 * it with an automatic rollback (SECURITY.md 4.3): the live status shows the
 * countdown until the agent restores the previous ruleset unless the panel
 * confirms the change over a new connection.
 *
 * Inputs: `serverId` and `role` of the signed-in user. Hidden actions are a
 * convenience only; the panel enforces roles anyway.
 */
@Component({
  selector: 'app-firewall-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ApplyStatus,
    PlanView,
    RulesetEditor,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZDisclosure,
    ZField,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSelect,
    ZSkeleton,
    ZSpecList,
    ZTable,
    ZTableContainer,
  ],
  templateUrl: './firewall-tab.html',
  styles: `
    .fw-foreign {
      margin: 0;
      padding: 0;
      list-style: none;
      display: grid;
      gap: var(--space-1);
    }
    .fw-foreign li {
      overflow-wrap: anywhere;
    }
    .fw-warnings {
      margin: 0;
      padding-inline-start: var(--space-5);
    }
  `,
})
export class FirewallTab {
  /** Server whose firewall is shown. */
  readonly serverId = input.required<string>();
  /** Role of the signed-in user; operator and admin may change the firewall. */
  readonly role = input<Role>(Role.READONLY);

  private readonly api = inject(FirewallApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(FIREWALL_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.firewall;
  protected readonly skeletonRows = [0, 1, 2];

  protected readonly canWrite = computed(() => this.role() >= Role.OPERATOR);

  protected readonly state = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.api.getFirewall(params.serverId, abortSignal),
  });

  protected readonly applies = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) =>
      this.api.listApplies(params.serverId, this.settings.appliesListLimit, abortSignal),
  });

  /** Templates for "Vorlage laden"; only loaded for users who may change the firewall. */
  protected readonly templates = resource({
    params: () => (this.canWrite() ? { load: true } : undefined),
    loader: ({ abortSignal }) => this.api.listTemplates(abortSignal),
  });

  /** The server itself, for its name; failures are tolerated. */
  private readonly server = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.serverApi.getServer(params.serverId, abortSignal),
  });

  protected readonly serverName = computed(() =>
    this.server.hasValue() ? this.server.value().name : '',
  );

  /** The ruleset as the agent reported it, as a draft. */
  protected readonly base = signal<Draft>(toDraft(undefined));
  /** The local draft being edited. */
  protected readonly draft = signal<Draft>(toDraft(undefined));
  protected readonly dirty = computed(() => !sameDraft(this.draft(), this.base()));
  protected readonly draftInvalid = computed(
    () => draftError(this.draft(), this.settings.limits.maxRules) !== undefined,
  );

  protected readonly plan = signal<PlanFirewallResponse | undefined>(undefined);
  /** The draft the plan was made for; editing afterwards discards the plan. */
  private readonly plannedDraft = signal<Draft | undefined>(undefined);
  protected readonly planning = signal(false);
  protected readonly planError = signal<FirewallErrorView | undefined>(undefined);

  protected readonly activeApply = signal<string | undefined>(undefined);
  protected readonly selectedTemplate = signal('');

  protected readonly view = computed(() => {
    if (!this.state.hasValue()) {
      return undefined;
    }
    const s = this.state.value();
    const observed = toDate(s.observedAt);
    const pendingDeadline = toDate(s.pendingRollbackDeadline);
    const items: ZSpecItem[] = [
      {
        term: this.T.status.backend,
        value: s.backend || this.T.status.backendUnbekannt,
        mono: !!s.backend,
      },
      {
        term: this.T.status.aktiv,
        value: s.active ? this.T.status.aktivJa : this.T.status.aktivNein,
      },
      {
        term: this.T.status.verwaltet,
        value: s.managed ? this.T.status.verwaltetJa : this.T.status.verwaltetNein,
      },
      {
        term: this.T.status.kubernetes,
        value: s.kubernetesNode ? this.T.status.kubernetesJa : this.T.status.kubernetesNein,
      },
    ];
    if (observed) {
      items.push({ term: this.T.status.stand, value: formatDateTime(observed, this.locale) });
    }
    if (s.rulesetHash) {
      items.push({ term: this.T.status.hash, value: s.rulesetHash.slice(0, 16), mono: true });
    }
    return {
      state: s,
      items,
      warnings: toWarningViews(s.warnings),
      pendingText: pendingDeadline
        ? this.T.status.ausstehendText(formatDateTime(pendingDeadline, this.locale))
        : '',
      // Without a backend the agent could not report anything worth editing.
      editable: this.canWrite() && s.connected && !s.observeError && !!s.backend,
    };
  });

  protected readonly loadError = computed(() => {
    const err = this.state.error();
    return err ? firewallError(err) : undefined;
  });

  protected readonly applyRows = computed(() => {
    if (!this.applies.hasValue()) {
      return [];
    }
    const list = this.applies.value();
    const latestConfirmed = list.find((a) => a.state === FirewallApplyState.CONFIRMED)?.id;
    return list.map((a) => {
      const created = toDate(a.createdAt);
      return {
        id: a.id,
        state: applyStateView(a.state),
        createdText: created ? formatDateTime(created, this.locale) : '–',
        source: a.templateName || this.T.anwendung.fakten.eigene,
        createdBy: a.createdBy || '–',
        warnings: a.warnings.length,
        // Only the latest confirmed apply can be reverted, and only while it is the newest one.
        revertible: a.id === latestConfirmed && list[0]?.id === a.id && !!a.previousRuleset,
      };
    });
  });

  protected readonly templateOptions = computed(() =>
    this.templates.hasValue()
      ? this.templates.value().map((t) => ({ value: t.name, label: t.name }))
      : [],
  );

  constructor() {
    // A fresh state replaces the draft unless the user has unsaved edits.
    effect(() => {
      if (!this.state.hasValue()) {
        return;
      }
      const s = this.state.value();
      const next = toDraft(s.ruleset);
      untracked(() => {
        const wasClean = !this.dirty();
        this.base.set(next);
        if (wasClean) {
          this.draft.set(next);
        }
        if (s.pendingApplyId && !this.activeApply()) {
          this.activeApply.set(s.pendingApplyId);
        }
      });
    });
    // Editing the draft after planning discards the plan.
    effect(() => {
      const d = this.draft();
      untracked(() => {
        const planned = this.plannedDraft();
        if (planned && !sameDraft(planned, d)) {
          this.plan.set(undefined);
          this.plannedDraft.set(undefined);
        }
      });
    });
  }

  /** Reloads state and applies unless a load is already running. */
  protected reload(): void {
    if (!this.state.isLoading()) {
      this.state.reload();
    }
    if (!this.applies.isLoading()) {
      this.applies.reload();
    }
  }

  protected discard(): void {
    this.draft.set(this.base());
    this.closePlan();
  }

  protected closePlan(): void {
    this.plan.set(undefined);
    this.plannedDraft.set(undefined);
    this.planError.set(undefined);
  }

  /** Replaces the draft by the ruleset of the chosen template. */
  protected loadTemplate(): void {
    const name = this.selectedTemplate();
    const tpl = this.templates.hasValue()
      ? this.templates.value().find((t) => t.name === name)
      : undefined;
    if (!tpl) {
      return;
    }
    this.draft.set(toDraft(tpl.ruleset));
    this.toast.success(this.T.regeln.vorlageGeladen(tpl.name));
  }

  /** Plans the current draft. */
  async createPlan(): Promise<void> {
    const draft = this.draft();
    this.planning.set(true);
    this.planError.set(undefined);
    try {
      const plan = await this.api.plan(this.serverId(), { ruleset: toApiRuleset(draft) });
      this.plan.set(plan);
      this.plannedDraft.set(draft);
    } catch (err) {
      this.plan.set(undefined);
      this.planError.set(firewallError(err));
    } finally {
      this.planning.set(false);
    }
  }

  /** Opens the apply dialog for the planned draft and follows the started apply. */
  async applyPlan(): Promise<void> {
    const plan = this.plan();
    const planned = this.plannedDraft();
    const state = this.state.hasValue() ? this.state.value() : undefined;
    if (!plan || !planned) {
      return;
    }
    const source: FirewallSource = { ruleset: toApiRuleset(planned) };
    const data: ApplyDialogData = {
      serverId: this.serverId(),
      serverName: this.serverName() || this.serverId(),
      source,
      plan,
      expectedCurrentHash: state?.managed ? state.rulesetHash : '',
    };
    const ref = this.dialog.open<ApplyFirewallResponse>(ApplyDialog, { data });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!res) {
      return;
    }
    this.toast.success(this.T.anwendung.gestartet);
    this.closePlan();
    this.activeApply.set(res.applyId);
    this.applies.reload();
  }

  protected showApply(id: string): void {
    this.activeApply.set(id);
  }

  /** An apply ended: the agent state changed, so the draft follows it. */
  protected applyFinished(apply: FirewallApply): void {
    if (
      apply.state === FirewallApplyState.CONFIRMED ||
      apply.state === FirewallApplyState.ROLLED_BACK
    ) {
      // The applied (or restored) ruleset becomes the new base; a clean draft follows.
      this.draft.set(this.base());
    }
    this.reload();
  }

  /** Reverts the latest confirmed apply (applies its previous ruleset again). */
  async revert(applyId: string): Promise<void> {
    const name = this.serverName() || this.serverId();
    const D = this.T.verlauf.rueckgaengigDialog;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: D.titel(name),
        body: D.text,
        confirmLabel: D.bestaetigen,
        cancelLabel: D.abbrechen,
        danger: true,
        requireText: name,
        requireLabel: D.feld,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    try {
      const res = await this.stepUp.run(() =>
        this.api.rollback(this.serverId(), applyId, true, name),
      );
      this.toast.success(this.T.verlauf.rueckgaengigGestartet);
      this.activeApply.set(res.revertApplyId || applyId);
      this.applies.reload();
    } catch (err) {
      this.toast.error(firewallError(err).message, { title: this.T.anwendung.zurueckFehler });
    }
  }
}
