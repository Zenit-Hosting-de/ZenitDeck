import { ChangeDetectionStrategy, Component, computed, inject, resource, signal } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZDialog,
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  FirewallPolicy,
  type ApplyFirewallResponse,
  type FirewallTemplate,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { ApplyDialog, type ApplyDialogData } from './apply-dialog';
import { ApplyStatus } from './apply-status';
import { FirewallApi } from './firewall-api';
import { firewallError, type FirewallErrorView } from './firewall-errors';
import { FIREWALL_SETTINGS } from './firewall-settings';
import { PlanView } from './plan-view';
import { ServerPickDialog, type ServerPickDialogData } from './server-pick-dialog';
import { TemplateDialog, type TemplateDialogData } from './template-dialog';
import { TEXTE } from '../../i18n/texte';

/** A template planned for one server. */
interface TemplatePlan {
  readonly template: string;
  readonly server: Server;
  readonly plan: PlanFirewallResponse;
}

/**
 * Page "Firewall-Vorlagen" (`/firewall-templates`): the reusable rulesets
 * with create, edit (same rule editor as the server tab) and delete for
 * operators and admins, and "Auf Server anwenden": pick a server, review the
 * plan (native diff, lockout warnings) and apply it with the protected,
 * automatically rolled back apply of the server tab. The role comes from
 * the session; the panel enforces it anyway.
 */
@Component({
  selector: 'app-firewall-templates-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ApplyStatus,
    PlanView,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  templateUrl: './templates-page.html',
  styles: `
    .fw-actions {
      display: flex;
      gap: var(--space-1);
      justify-content: flex-end;
      white-space: nowrap;
    }
  `,
})
export class TemplatesPage {
  private readonly api = inject(FirewallApi);
  private readonly session = inject(Session);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly limits = inject(FIREWALL_SETTINGS).limits;

  protected readonly T = TEXTE.firewall.vorlagen;
  protected readonly TF = TEXTE.firewall;
  protected readonly policyText = TEXTE.firewall.richtlinie;
  protected readonly skeletonRows = [0, 1, 2];

  protected readonly canWrite = computed(
    () => (this.session.user()?.role ?? Role.UNSPECIFIED) >= Role.OPERATOR,
  );

  protected readonly templates = resource({
    loader: ({ abortSignal }) => this.api.listTemplates(abortSignal),
  });

  protected readonly rows = computed(() => {
    if (!this.templates.hasValue()) {
      return [];
    }
    return [...this.templates.value()]
      .sort((a, b) => a.name.localeCompare(b.name))
      .map((t) => {
        const updated = toDate(t.updatedAt) ?? toDate(t.createdAt);
        return {
          template: t,
          ruleCount: t.ruleset?.rules.length ?? 0,
          policy:
            t.ruleset?.inputPolicy === FirewallPolicy.ACCEPT
              ? this.policyText['accept']
              : this.policyText['drop'],
          updatedText: updated ? formatDateTime(updated, this.locale) : '–',
        };
      });
  });

  protected readonly loadError = computed(() => {
    const err = this.templates.error();
    return err ? firewallError(err) : undefined;
  });

  protected readonly planned = signal<TemplatePlan | undefined>(undefined);
  protected readonly planning = signal('');
  protected readonly planError = signal<FirewallErrorView | undefined>(undefined);
  protected readonly activeApply = signal<{ applyId: string; serverId: string } | undefined>(
    undefined,
  );

  protected readonly planTitle = computed(() => {
    const p = this.planned();
    return p ? this.T.planFuer(p.template, p.server.name) : '';
  });

  async create(): Promise<void> {
    await this.edit(undefined);
  }

  async edit(template: FirewallTemplate | undefined): Promise<void> {
    const data: TemplateDialogData = { template };
    const ref = this.dialog.open<FirewallTemplate>(TemplateDialog, { data });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (saved) {
      this.toast.success(this.T.gespeichert(saved.name));
      this.templates.reload();
    }
  }

  async remove(template: FirewallTemplate): Promise<void> {
    const D = this.T.loeschenDialog;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: D.titel(template.name),
        body: D.text,
        confirmLabel: D.bestaetigen,
        cancelLabel: D.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    try {
      await this.api.deleteTemplate(template.id);
      this.toast.success(this.T.geloescht(template.name));
      if (this.planned()?.template === template.name) {
        this.planned.set(undefined);
      }
      this.templates.reload();
    } catch (err) {
      this.toast.error(firewallError(err).message, { title: this.T.loeschenFehler });
    }
  }

  /** Picks a server and plans the template for it. */
  async applyToServer(template: FirewallTemplate): Promise<void> {
    const data: ServerPickDialogData = { templateName: template.name };
    const ref = this.dialog.open<Server>(ServerPickDialog, { data });
    const server = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!server) {
      return;
    }
    this.planning.set(template.id);
    this.planError.set(undefined);
    this.planned.set(undefined);
    try {
      const plan = await this.api.plan(server.id, { templateName: template.name });
      this.planned.set({ template: template.name, server, plan });
    } catch (err) {
      this.planError.set(firewallError(err));
    } finally {
      this.planning.set('');
    }
  }

  /** Opens the apply dialog for the planned template. */
  async applyPlanned(): Promise<void> {
    const p = this.planned();
    if (!p) {
      return;
    }
    const data: ApplyDialogData = {
      serverId: p.server.id,
      serverName: p.server.name,
      source: { templateName: p.template },
      plan: p.plan,
      expectedCurrentHash: '',
    };
    const ref = this.dialog.open<ApplyFirewallResponse>(ApplyDialog, { data });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!res) {
      return;
    }
    this.toast.success(TEXTE.firewall.anwendung.gestartet);
    this.planned.set(undefined);
    this.activeApply.set({ applyId: res.applyId, serverId: p.server.id });
  }
}
