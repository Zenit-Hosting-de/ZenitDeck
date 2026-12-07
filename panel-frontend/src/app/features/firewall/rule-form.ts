import { schema, validate, type Schema } from '@angular/forms/signals';
import type { Action, Direction, DraftRule, Protocol } from './firewall-model';
import { newRuleKey } from './firewall-model';
import type { FirewallLimits } from './firewall-settings';
import {
  COMMENT_PATTERN,
  INTERFACE_PATTERN,
  checkAddresses,
  checkPorts,
  formatPorts,
  splitList,
  type AddressCheck,
} from './validation';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.firewall.regelDialog.fehler;

/** Form model of one rule: every list as the text the user types. */
export interface RuleModel {
  direction: Direction;
  action: Action;
  protocol: Protocol;
  /** "22, 8000-8100"; empty = all ports. */
  ports: string;
  /** Addresses or CIDRs separated by commas; empty = any. */
  sources: string;
  destinations: string;
  iface: string;
  comment: string;
  log: boolean;
}

/** The model of a new rule: incoming TCP, accepted. */
export function emptyRuleModel(): RuleModel {
  return {
    direction: 'in',
    action: 'accept',
    protocol: 'tcp',
    ports: '',
    sources: '',
    destinations: '',
    iface: '',
    comment: '',
    log: false,
  };
}

/** The model of an existing draft rule. */
export function ruleToModel(rule: DraftRule): RuleModel {
  return {
    direction: rule.direction,
    action: rule.action,
    protocol: rule.protocol,
    ports: formatPorts(rule.ports),
    sources: rule.sources.join(', '),
    destinations: rule.destinations.join(', '),
    iface: rule.iface,
    comment: rule.comment,
    log: rule.log,
  };
}

/**
 * The draft rule of a valid model. `base` keeps id and key of the edited
 * rule; without it the rule is new (empty id, the panel derives one).
 * Call only with a model that passed {@link ruleSchema}.
 */
export function modelToRule(model: RuleModel, base?: DraftRule): DraftRule {
  const portsAllowed = model.protocol === 'tcp' || model.protocol === 'udp';
  const ports = portsAllowed ? checkPorts(model.ports, Number.MAX_SAFE_INTEGER) : undefined;
  return {
    key: base?.key ?? newRuleKey(),
    id: base?.id ?? '',
    direction: model.direction,
    action: model.action,
    protocol: model.protocol,
    ports: ports?.ok ? ports.ranges : [],
    sources: splitList(model.sources),
    destinations: splitList(model.destinations),
    iface: model.iface.trim(),
    comment: model.comment.trim(),
    log: model.log,
  };
}

type Check = string | undefined;

/** Error of the ports field for the chosen protocol. */
export function portsError(text: string, protocol: Protocol, max: number): Check {
  if (protocol !== 'tcp' && protocol !== 'udp') {
    return text.trim() === '' ? undefined : TEXTE.firewall.regelDialog.portsNurTcpUdp;
  }
  const result = checkPorts(text, max);
  if (result.ok) {
    return undefined;
  }
  return result.tooMany ? F.zuVielePorts(max) : F.portUngueltig(result.invalid ?? '');
}

function addressMessage(result: AddressCheck, max: number): Check {
  if (result.ok) {
    return undefined;
  }
  if (result.tooMany) {
    return F.zuVieleAdressen(max);
  }
  return result.matchesAll !== undefined
    ? F.adresseAlle(result.matchesAll)
    : F.adresseUngueltig(result.invalid ?? '');
}

/** Error of an address field. */
export function addressError(text: string, max: number): Check {
  return addressMessage(checkAddresses(text, max), max);
}

/**
 * Error of the destinations including the family check against the sources
 * (IPv4 sources with only IPv6 destinations would never match).
 */
export function destinationsError(sources: string, destinations: string, max: number): Check {
  const dst = checkAddresses(destinations, max);
  const own = addressMessage(dst, max);
  if (own) {
    return own;
  }
  const src = checkAddresses(sources, max);
  if (src.ok && dst.ok && src.family !== 0 && dst.family !== 0 && (src.family & dst.family) === 0) {
    return F.familien;
  }
  return undefined;
}

/** Error of the interface name. */
export function interfaceError(text: string): Check {
  const v = text.trim();
  return v === '' || INTERFACE_PATTERN.test(v) ? undefined : F.schnittstelle;
}

/** Error of the comment. */
export function commentError(text: string, maxLength: number): Check {
  const v = text.trim();
  if ([...v].length > maxLength) {
    return F.kommentarLang(maxLength);
  }
  return COMMENT_PATTERN.test(v) ? undefined : F.kommentarZeichen;
}

const err = (kind: string, message: Check) => (message ? { kind, message } : undefined);

/** Signal Forms validation of one rule (ports, CIDRs, interface, comment). */
export function ruleSchema(limits: FirewallLimits): Schema<RuleModel> {
  return schema<RuleModel>((p) => {
    validate(p.ports, ({ value, valueOf }) =>
      err('ports', portsError(value(), valueOf(p.protocol), limits.maxPortsPerRule)),
    );
    validate(p.sources, ({ value }) =>
      err('address', addressError(value(), limits.maxAddressesPerRule)),
    );
    validate(p.destinations, ({ value, valueOf }) =>
      err('address', destinationsError(valueOf(p.sources), value(), limits.maxAddressesPerRule)),
    );
    validate(p.iface, ({ value }) => err('interface', interfaceError(value())));
    validate(p.comment, ({ value }) =>
      err('comment', commentError(value(), limits.maxCommentLength)),
    );
  });
}
