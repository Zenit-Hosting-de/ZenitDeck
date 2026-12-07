import type { ZBadgeStatus } from 'zenit-ui';
import { ServerStatus } from '../../gen/zenitdeck/api/v1/server_pb';
import { TEXTE } from '../i18n/texte';

/** Badge colour and word for a server status; the word always accompanies the colour. */
export interface StatusView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** Maps a {@link ServerStatus} to its badge. */
export function statusView(status: ServerStatus): StatusView {
  switch (status) {
    case ServerStatus.ONLINE:
      return { badge: 'success', text: TEXTE.status.online };
    case ServerStatus.OFFLINE:
      return { badge: 'danger', text: TEXTE.status.offline };
    default:
      return { badge: 'neutral', text: TEXTE.status.unbekannt };
  }
}
