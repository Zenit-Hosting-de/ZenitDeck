import { ChangeDetectionStrategy, Component } from '@angular/core';
import { RouterOutlet } from '@angular/router';
import { ZToastOutlet } from 'zenit-ui';

/** Root component: the routed page plus the single toast outlet of zenit-ui. */
@Component({
  selector: 'app-root',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterOutlet, ZToastOutlet],
  template: `
    <router-outlet />
    <z-toast-outlet />
  `,
})
export class App {}
