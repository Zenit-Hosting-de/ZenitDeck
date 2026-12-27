import { ChangeDetectionStrategy, Component } from '@angular/core';
import { ZPageHeader } from 'zenit-ui';
import { RolloutList } from './rollout-list';
import { TEXTE } from '../../i18n/texte';

/** Page "Rollouts" (route `/rollouts`): every staged rollout of the panel. */
@Component({
  selector: 'app-rollouts-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RolloutList, ZPageHeader],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="T.untertitel(0)" />
      <app-rollout-list />
    </div>
  `,
})
export class RolloutsPage {
  protected readonly T = TEXTE.rollouts;
}
