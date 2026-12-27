import { ChangeDetectionStrategy, Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZAlert, ZButton, ZIcon, ZPageHeader, ZPanel } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';

/**
 * Audit hub page (`/audit`): lists the audit views currently backed by panel
 * RPCs (terminal session records and replays) and notes that no central
 * audit log API exists yet.
 */
@Component({
  selector: 'app-audit-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZAlert, ZButton, ZIcon, ZPageHeader, ZPanel],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="T.untertitel" />

      <z-panel [title]="T.terminalTitel" headingLevel="2">
        <div class="z-stack">
          <p class="body-sm z-muted">{{ T.terminalText }}</p>
          <div>
            <a
              zBtn="secondary"
              routerLink="/audit/terminal-sessions"
              data-testid="audit-terminal-link"
            >
              <z-icon name="terminal" />{{ T.terminalOeffnen }}
            </a>
          </div>
        </div>
      </z-panel>

      <z-alert status="info" icon="info" [title]="T.hinweisTitel" data-testid="audit-api-notice">
        {{ T.hinweisText }}
      </z-alert>
    </div>
  `,
})
export class AuditPage {
  protected readonly T = TEXTE.audit;
}
