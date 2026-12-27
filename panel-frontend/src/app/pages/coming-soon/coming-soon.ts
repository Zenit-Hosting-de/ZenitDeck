import { ChangeDetectionStrategy, Component, input } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZButton, ZEmptyAction, ZEmptyState, ZPageHeader, ZPanel } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';

/**
 * Page for areas that are announced in the navigation but come in a later
 * phase (clusters, Kubernetes, alerts, audit). The area name arrives as route
 * data `area`.
 */
@Component({
  selector: 'app-coming-soon',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZButton, ZEmptyAction, ZEmptyState, ZPageHeader, ZPanel],
  template: `
    <div class="z-stack">
      <z-page-header [title]="area()" />
      <z-panel>
        <z-empty-state [title]="T.titel(area())">
          {{ T.text }}
          <a zEmptyAction zBtn="secondary" routerLink="/servers">{{ T.zurServeruebersicht }}</a>
        </z-empty-state>
      </z-panel>
    </div>
  `,
})
export class ComingSoon {
  /** Name of the area, bound from the route data. */
  readonly area = input.required<string>();

  protected readonly T = TEXTE.bald;
}
