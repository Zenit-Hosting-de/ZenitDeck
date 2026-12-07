import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/** Route of the SSH key library below the shell. */
export const SSH_KEYS_ROUTES: Routes = [
  {
    path: 'ssh-keys',
    title: `${TEXTE.sshKeys.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./ssh-keys-page').then((m) => m.SshKeysPage),
  },
];
