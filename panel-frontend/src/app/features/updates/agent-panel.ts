import { ChangeDetectionStrategy, Component, computed, inject, input, output, resource, signal } from '@angular/core';
import { ZBadge, ZButton, ZIcon, ZPanel, ZPanelActions, ZTooltip } from 'zenit-ui';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { ServerApi } from '../../core/api/server-api';
import { AgentUpdateFlow } from './agent-update-flow';
import { newestAgentVersion, toAgentInfo } from './agent-versions';
import { JobProgress } from './job-progress';
import { TEXTE } from '../../i18n/texte';

/**
 * Panel "Agent" of the server updates tab: the running agent version, whether
 * a newer agent is known (compared with the newest agent of the fleet, since
 * the API names the panel's newest release only when an update starts),
 * whether the agent allows self-updates, and "Agent aktualisieren"
 * (operator) with the live progress of the started "updates.agent" job.
 */
@Component({
  selector: 'app-agent-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [JobProgress, ZBadge, ZButton, ZIcon, ZPanel, ZPanelActions, ZTooltip],
  template: `
    <z-panel [title]="A.panel" headingLevel="3" data-testid="agent-panel">
      @if (canWrite() && info()) {
        <button
          zPanelActions
          zBtn="secondary"
          size="sm"
          type="button"
          data-testid="action-agent-update"
          [loading]="starting()"
          (click)="update()"
        >
          <z-icon name="upgrade" />{{ A.aktualisieren }}
        </button>
      }
      @if (info(); as i) {
        <div class="z-stack">
          <div class="z-cluster">
            <span class="caption z-muted">{{ A.version }}</span>
            <span class="z-mono" data-testid="agent-version">{{ i.version || A.unbekannt }}</span>
            @switch (i.freshness) {
              @case ('newer') {
                <span tabindex="0" role="note" [zTooltip]="A.neuerText(newest() ?? '')">
                  <z-badge status="warning" dot data-testid="agent-freshness">{{ A.neuer }}</z-badge>
                </span>
              }
              @case ('current') {
                <span tabindex="0" role="note" [zTooltip]="A.aktuellText">
                  <z-badge status="success" dot data-testid="agent-freshness">{{ A.aktuell }}</z-badge>
                </span>
              }
            }
            @if (!i.selfUpdate) {
              <span tabindex="0" role="note" [zTooltip]="A.selbstUpdateAusText">
                <z-badge status="neutral" data-testid="agent-self-update-off">{{
                  A.selbstUpdateAus
                }}</z-badge>
              </span>
            }
          </div>
          @if (!i.online) {
            <p class="body-sm z-muted">{{ A.getrennt }}</p>
          }
          <p class="caption z-subtle">{{ A.referenzHinweis }}</p>
        </div>
      }
    </z-panel>
    @if (activeJob(); as jobId) {
      <app-job-progress
        [jobId]="jobId"
        [canWrite]="canWrite()"
        (finished)="jobFinished($event)"
        (closed)="activeJob.set(undefined)"
      />
    }
  `,
  host: { class: 'z-stack' },
})
export class AgentPanel {
  /** The server; `undefined` while loading. */
  readonly server = input<Server | undefined>();
  /** True if the user may update agents (operator or admin). */
  readonly canWrite = input(false);
  /** Emitted when an agent update job ended, so the page can reload the server. */
  readonly changed = output<JobState>();

  private readonly serverApi = inject(ServerApi);
  private readonly flow = inject(AgentUpdateFlow);
  protected readonly A = TEXTE.updates.agent;
  protected readonly starting = signal(false);
  protected readonly activeJob = signal<string | undefined>(undefined);

  /** All servers, for the newest agent version of the fleet; failures leave it unknown. */
  private readonly fleet = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  protected readonly newest = computed(() => {
    const versions = this.fleet.hasValue() ? this.fleet.value().map((s) => s.agentVersion) : [];
    const own = this.server()?.agentVersion;
    return newestAgentVersion(own ? [...versions, own] : versions);
  });

  protected readonly info = computed(() => {
    const server = this.server();
    // Without the fleet nothing is known about newer agents.
    return server
      ? toAgentInfo(server, this.fleet.hasValue() ? this.newest() : undefined)
      : undefined;
  });

  /** Opens the agent update dialog and follows the started job. */
  async update(): Promise<void> {
    const i = this.info();
    if (!i) {
      return;
    }
    this.starting.set(true);
    try {
      const res = await this.flow.run([{ id: i.serverId, name: i.name, version: i.version }]);
      const jobId = res?.targets.find((t) => t.jobId)?.jobId;
      if (jobId) {
        this.activeJob.set(jobId);
      }
    } finally {
      this.starting.set(false);
    }
  }

  protected jobFinished(state: JobState): void {
    if (!this.fleet.isLoading()) {
      this.fleet.reload();
    }
    this.changed.emit(state);
  }
}
