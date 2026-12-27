import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZField,
  ZIcon,
  ZInput,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZTabGroup,
  ZTabPanel,
  ZToast,
} from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { Session } from '../../core/auth/session';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import {
  ACTION_FIELDS,
  ACTION_KINDS,
  defaultAction,
  definitionJson,
  emptyDefinition,
  kindText,
  listToText,
  mapToText,
  parseDefinition,
  rulesToText,
  textToList,
  textToMap,
  textToRules,
  type ActionKind,
  type FieldKind,
  type ParamDef,
  type ParamType,
  type PlaybookDef,
  type StepDef,
} from './playbook-model';
import { PlaybooksApi } from './playbooks-api';
import { PLAYBOOKS_SETTINGS } from './playbooks-settings';
import { TEXTE } from '../../i18n/texte';

let nextId = 0;

/**
 * Page "Playbook erstellen/bearbeiten" (`/playbooks/new`,
 * `/playbooks/:id/edit`): a form based step builder (one typed action per
 * step, fields per action kind, OS family and parameter conditions) and a
 * JSON view of the complete definition. Built-in playbooks and users below
 * admin see the definition read-only; built-ins can be copied.
 */
@Component({
  selector: 'app-playbook-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    PhCodeEditor,
    RouterLink,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZField,
    ZIcon,
    ZInput,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZTabGroup,
    ZTabPanel,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="title()">
        <a zBtn="ghost" routerLink="/playbooks"><z-icon name="arrow_back" />{{ E.zurueck }}</a>
        @if (!readOnly()) {
          <button
            zBtn="primary"
            type="button"
            data-testid="editor-save"
            [loading]="saving()"
            (click)="save()"
          >
            {{ E.speichern }}
          </button>
        } @else if (isAdmin() && builtin()) {
          <button zBtn="secondary" type="button" data-testid="editor-copy" (click)="copy()">
            {{ E.kopieren }}
          </button>
        }
      </z-page-header>

      @if (builtin()) {
        <z-alert status="info" icon="info" [title]="E.eingebautHinweis" />
      }
      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="E.speichernFehlerTitel" data-testid="editor-error">
          {{ e.message }}
          @if (e.detail) {
            <div class="z-mono">{{ e.detail }}</div>
          }
        </z-alert>
      }
      @if (jsonError(); as je) {
        <z-alert status="danger" icon="error" [title]="E.jsonFehler(je)" data-testid="json-error" />
      }

      <z-tab-group [ariaLabel]="E.ansichten" [value]="view()" (valueChange)="switchView($event)">
        <z-tab-panel value="form" [label]="E.formular">
          <div class="z-stack">
            <z-panel [title]="E.allgemein" headingLevel="2">
              <div class="z-stack">
                <div class="z-cluster">
                  <z-field [label]="E.name" [for]="uid + '-name'" [hint]="E.nameHinweis">
                    <input
                      zInput
                      mono
                      autocomplete="off"
                      data-testid="def-name"
                      [id]="uid + '-name'"
                      [readOnly]="readOnly()"
                      [value]="def().name"
                      (input)="patch({ name: val($event) })"
                    />
                  </z-field>
                  <z-field [label]="E.titel" [for]="uid + '-title'">
                    <input
                      zInput
                      autocomplete="off"
                      data-testid="def-title"
                      [id]="uid + '-title'"
                      [readOnly]="readOnly()"
                      [value]="def().title"
                      (input)="patch({ title: val($event) })"
                    />
                  </z-field>
                </div>
                <z-field [label]="E.beschreibung" [for]="uid + '-desc'">
                  <textarea
                    zInput
                    rows="3"
                    [id]="uid + '-desc'"
                    [readOnly]="readOnly()"
                    [value]="def().description ?? ''"
                    (input)="patch({ description: val($event) })"
                  ></textarea>
                </z-field>
                <z-checkbox
                  [disabled]="readOnly()"
                  [checked]="def().destructive === true"
                  (checkedChange)="patch({ destructive: $event })"
                  >{{ E.destruktiv }}</z-checkbox
                >
              </div>
            </z-panel>

            <z-panel [title]="E.parameter" headingLevel="2">
              <div class="z-stack">
                @for (p of params(); track $index; let i = $index) {
                  <fieldset class="z-stack pb-box" data-testid="param">
                    <legend class="title-sm z-mono">{{ p.name || '–' }}</legend>
                    <div class="z-cluster">
                      <z-field [label]="E.parameterName" [for]="uid + '-pn' + i" [hint]="E.parameterNameHinweis">
                        <input
                          zInput
                          mono
                          autocomplete="off"
                          [id]="uid + '-pn' + i"
                          [readOnly]="readOnly()"
                          [value]="p.name"
                          (input)="patchParam(i, { name: val($event) })"
                        />
                      </z-field>
                      <z-field [label]="E.parameterLabel" [for]="uid + '-pl' + i">
                        <input
                          zInput
                          autocomplete="off"
                          [id]="uid + '-pl' + i"
                          [readOnly]="readOnly()"
                          [value]="p.label ?? ''"
                          (input)="patchParam(i, { label: val($event) })"
                        />
                      </z-field>
                      <z-field [label]="E.parameterTyp" [for]="uid + '-pt' + i">
                        <z-select>
                          <select
                            [id]="uid + '-pt' + i"
                            [disabled]="readOnly()"
                            [value]="p.type"
                            (change)="patchParam(i, { type: $any(val($event)), default: undefined })"
                          >
                            @for (t of paramTypes; track t) {
                              <option [value]="t" [selected]="t === p.type">{{ E.typen[t] }}</option>
                            }
                          </select>
                        </z-select>
                      </z-field>
                    </div>
                    <div class="z-cluster">
                      @if (p.type === 'bool') {
                        <z-checkbox
                          [disabled]="readOnly()"
                          [checked]="p.default === true"
                          (checkedChange)="patchParam(i, { default: $event })"
                          >{{ E.parameterStandard }}</z-checkbox
                        >
                      } @else {
                        <z-field
                          [label]="E.parameterStandard"
                          [for]="uid + '-pd' + i"
                          [hint]="p.type === 'list' ? E.parameterStandardHinweis : ''"
                        >
                          <textarea
                            zInput
                            mono
                            rows="2"
                            [id]="uid + '-pd' + i"
                            [readOnly]="readOnly()"
                            [value]="defaultText(p)"
                            (input)="setDefault(i, val($event))"
                          ></textarea>
                        </z-field>
                      }
                      @if (p.type === 'enum') {
                        <z-field [label]="E.parameterOptionen" [for]="uid + '-po' + i">
                          <textarea
                            zInput
                            mono
                            rows="2"
                            [id]="uid + '-po' + i"
                            [readOnly]="readOnly()"
                            [value]="(p.options ?? []).join('\\n')"
                            (input)="patchParam(i, { options: items(val($event)) })"
                          ></textarea>
                        </z-field>
                      }
                      @if (p.type === 'string' || p.type === 'list') {
                        <z-field [label]="E.parameterMuster" [for]="uid + '-pp' + i">
                          <input
                            zInput
                            mono
                            autocomplete="off"
                            [id]="uid + '-pp' + i"
                            [readOnly]="readOnly()"
                            [value]="p.pattern ?? ''"
                            (input)="patchParam(i, { pattern: val($event) || undefined })"
                          />
                        </z-field>
                      }
                    </div>
                    <div class="pb-row">
                      <z-checkbox
                        [disabled]="readOnly()"
                        [checked]="p.required === true"
                        (checkedChange)="patchParam(i, { required: $event || undefined })"
                        >{{ E.parameterPflicht }}</z-checkbox
                      >
                      @if (!readOnly()) {
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="E.parameterEntfernen(p.name)"
                          (click)="removeParam(i)"
                        >
                          <z-icon name="delete" />
                        </button>
                      }
                    </div>
                  </fieldset>
                } @empty {
                  <p class="pb-muted">{{ E.parameterLeer }}</p>
                }
                @if (!readOnly()) {
                  <div>
                    <button zBtn="secondary" size="sm" type="button" data-testid="param-add" (click)="addParam()">
                      <z-icon name="add" />{{ E.parameterNeu }}
                    </button>
                  </div>
                }
              </div>
            </z-panel>

            <z-panel [title]="E.schritte" headingLevel="2">
              <div class="z-stack">
                @for (s of def().steps; track $index; let i = $index) {
                  <fieldset class="z-stack pb-box" data-testid="step">
                    <legend class="title-sm">{{ E.schrittNr(i + 1) }} · {{ kindText(s.kind) }}</legend>
                    <div class="z-cluster">
                      <z-field [label]="E.schrittId" [for]="uid + '-si' + i">
                        <input
                          zInput
                          mono
                          autocomplete="off"
                          [id]="uid + '-si' + i"
                          [readOnly]="readOnly()"
                          [value]="s.id"
                          (input)="patchStep(i, { id: val($event) })"
                        />
                      </z-field>
                      <z-field [label]="E.schrittName" [for]="uid + '-sn' + i">
                        <input
                          zInput
                          autocomplete="off"
                          data-testid="step-name"
                          [id]="uid + '-sn' + i"
                          [readOnly]="readOnly()"
                          [value]="s.name"
                          (input)="patchStep(i, { name: val($event) })"
                        />
                      </z-field>
                      <z-field [label]="E.schrittArt" [for]="uid + '-sk' + i">
                        <z-select>
                          <select
                            data-testid="step-kind"
                            [id]="uid + '-sk' + i"
                            [disabled]="readOnly()"
                            (change)="setKind(i, val($event))"
                          >
                            @for (k of kinds; track k) {
                              <option [value]="k" [selected]="k === s.kind">{{ kindText(k) }}</option>
                            }
                          </select>
                        </z-select>
                      </z-field>
                    </div>
                    <div class="z-cluster">
                      @for (f of fieldsOf(s.kind); track f.key) {
                        @if (f.kind === 'bool') {
                          <z-checkbox
                            [disabled]="readOnly()"
                            [checked]="s.action[f.key] === true"
                            (checkedChange)="setField(i, f.key, 'bool', $event)"
                            >{{ E.felder[f.key] }}</z-checkbox
                          >
                        } @else if (f.kind === 'text' || f.kind === 'number') {
                          <z-field [label]="E.felder[f.key]" [for]="uid + '-f' + i + f.key">
                            <input
                              zInput
                              mono
                              autocomplete="off"
                              [attr.data-testid]="'field-' + f.key"
                              [id]="uid + '-f' + i + f.key"
                              [readOnly]="readOnly()"
                              [value]="fieldText(s, f.key, f.kind)"
                              (input)="setField(i, f.key, f.kind, val($event))"
                            />
                          </z-field>
                        } @else {
                          <z-field
                            [label]="E.felder[f.key]"
                            [for]="uid + '-f' + i + f.key"
                            [hint]="f.kind === 'rules' ? E.felder['rulesHinweis'] : f.kind === 'list' ? E.listeHinweis : ''"
                          >
                            <textarea
                              zInput
                              mono
                              rows="3"
                              [attr.data-testid]="'field-' + f.key"
                              [id]="uid + '-f' + i + f.key"
                              [readOnly]="readOnly()"
                              [value]="fieldText(s, f.key, f.kind)"
                              (change)="setField(i, f.key, f.kind, val($event))"
                            ></textarea>
                          </z-field>
                        }
                      }
                    </div>
                    <fieldset class="pb-row">
                      <legend class="title-sm">{{ E.schrittBedingung }}</legend>
                      @for (fam of osFamilies; track fam) {
                        <z-checkbox
                          [disabled]="readOnly()"
                          [checked]="hasFamily(s, fam)"
                          (checkedChange)="toggleFamily(i, fam, $event)"
                          >{{ fam }}</z-checkbox
                        >
                      }
                    </fieldset>
                    <div class="z-cluster">
                      <z-field [label]="E.schrittParameter" [for]="uid + '-sp' + i">
                        <z-select>
                          <select
                            [id]="uid + '-sp' + i"
                            [disabled]="readOnly()"
                            (change)="setWhenParam(i, val($event))"
                          >
                            <option value="" [selected]="!s.when?.param">{{ E.schrittParameterKeiner }}</option>
                            @for (b of boolParams(); track b) {
                              <option [value]="b" [selected]="s.when?.param === b">{{ b }}</option>
                            }
                          </select>
                        </z-select>
                      </z-field>
                    </div>
                    <div class="pb-row">
                      <z-checkbox
                        [disabled]="readOnly()"
                        [checked]="s.continue_on_error === true"
                        (checkedChange)="patchStep(i, { continue_on_error: $event || undefined })"
                        >{{ E.schrittWeiter }}</z-checkbox
                      >
                      @if (!readOnly()) {
                        <span class="pb-actions">
                          <button
                            zBtn="ghost"
                            iconOnly
                            size="sm"
                            type="button"
                            [disabled]="i === 0"
                            [attr.aria-label]="E.schrittHoch(i + 1)"
                            (click)="moveStep(i, -1)"
                          >
                            <z-icon name="arrow_upward" />
                          </button>
                          <button
                            zBtn="ghost"
                            iconOnly
                            size="sm"
                            type="button"
                            [disabled]="i === def().steps.length - 1"
                            [attr.aria-label]="E.schrittRunter(i + 1)"
                            (click)="moveStep(i, 1)"
                          >
                            <z-icon name="arrow_downward" />
                          </button>
                          <button
                            zBtn="ghost"
                            iconOnly
                            size="sm"
                            type="button"
                            [disabled]="def().steps.length === 1"
                            [attr.aria-label]="E.schrittEntfernen(i + 1)"
                            (click)="removeStep(i)"
                          >
                            <z-icon name="delete" />
                          </button>
                        </span>
                      }
                    </div>
                  </fieldset>
                }
                @if (!readOnly()) {
                  <div>
                    <button zBtn="secondary" size="sm" type="button" data-testid="step-add" (click)="addStep()">
                      <z-icon name="add" />{{ E.schrittNeu }}
                    </button>
                  </div>
                }
              </div>
            </z-panel>
          </div>
        </z-tab-panel>
        <z-tab-panel value="json" [label]="E.json">
          <app-ph-code-editor
            [label]="E.json"
            [hint]="E.jsonHinweis"
            [rows]="28"
            [readonly]="readOnly()"
            [maxLength]="settings.definitionMaxLength"
            [value]="json()"
            (valueChange)="json.set($event)"
          />
        </z-tab-panel>
      </z-tab-group>
    </div>
  `,
  styles: `
    .pb-box {
      border: 1px solid var(--border);
      border-radius: var(--radius-sm);
      padding: var(--space-4);
      margin: 0;
    }
    .pb-row {
      display: flex;
      gap: var(--space-3);
      align-items: center;
      flex-wrap: wrap;
      border: 0;
      padding: 0;
      margin: 0;
    }
    .pb-actions {
      display: flex;
      gap: var(--space-1);
      margin-left: auto;
    }
    .pb-muted {
      color: var(--text-muted);
      margin: 0;
    }
  `,
})
export class PlaybookEditor {
  /** Route parameter; empty for "new". */
  readonly id = input('');

  private readonly api = inject(PlaybooksApi);
  private readonly session = inject(Session);
  private readonly router = inject(Router);
  private readonly toast = inject(ZToast);
  protected readonly settings = inject(PLAYBOOKS_SETTINGS);

  protected readonly E = TEXTE.playbooks.editor;
  protected readonly uid = `pb-editor-${nextId++}`;
  protected readonly kinds = ACTION_KINDS;
  protected readonly paramTypes: ParamType[] = ['string', 'int', 'bool', 'enum', 'list'];
  protected readonly osFamilies = this.settings.osFamilies;
  protected readonly kindText = kindText;

  private readonly tabGroup = viewChild(ZTabGroup);
  protected readonly def = signal<PlaybookDef>(emptyDefinition());
  protected readonly json = signal('');
  protected readonly view = signal<'form' | 'json'>('form');
  protected readonly jsonError = signal('');
  protected readonly error = signal<ApiErrorView | undefined>(undefined);
  protected readonly saving = signal(false);
  protected readonly builtin = signal(false);
  /** Id of the playbook being edited; empty while creating (also after "copy"). */
  private readonly editingId = signal('');
  private readonly originalTitle = signal('');
  private loadGen = 0;

  protected readonly isAdmin = computed(
    () => (this.session.user()?.role ?? Role.UNSPECIFIED) >= Role.ADMIN,
  );
  protected readonly readOnly = computed(() => this.builtin() || !this.isAdmin());
  protected readonly title = computed(() => {
    if (this.readOnly() && this.editingId()) {
      return this.E.titelAnsehen(this.originalTitle());
    }
    return this.editingId() ? this.E.titelBearbeiten(this.originalTitle()) : this.E.titelNeu;
  });
  protected readonly params = computed(() => this.def().parameters ?? []);
  protected readonly boolParams = computed(() =>
    this.params()
      .filter((p) => p.type === 'bool' && p.name)
      .map((p) => p.name),
  );

  constructor() {
    effect(() => {
      const id = this.id();
      untracked(() => void this.load(id));
    });
  }

  private async load(id: string): Promise<void> {
    const gen = ++this.loadGen;
    this.editingId.set(id);
    this.builtin.set(false);
    this.originalTitle.set('');
    this.error.set(undefined);
    this.jsonError.set('');
    this.saving.set(false);
    this.def.set(emptyDefinition());
    this.json.set('');
    if (!id) {
      return;
    }
    try {
      const p = await this.api.getPlaybook(id);
      if (gen !== this.loadGen) {
        return;
      }
      this.builtin.set(p.builtin);
      this.originalTitle.set(p.title);
      this.def.set(parseDefinition(p.definitionJson));
      this.json.set(p.definitionJson);
    } catch (err) {
      if (gen !== this.loadGen) {
        return;
      }
      this.error.set(apiError(err));
    }
  }

  protected val(ev: Event): string {
    return (ev.target as HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement).value;
  }

  protected items(text: string): string[] {
    return text
      .split('\n')
      .map((l) => l.trim())
      .filter((l) => l !== '');
  }

  protected patch(p: Partial<PlaybookDef>): void {
    this.def.update((d) => ({ ...d, ...p }));
  }

  protected patchParam(i: number, p: Partial<ParamDef>): void {
    this.def.update((d) => {
      const params = [...(d.parameters ?? [])];
      params[i] = { ...params[i], ...p };
      return { ...d, parameters: params };
    });
  }

  protected defaultText(p: ParamDef): string {
    if (p.default === undefined) {
      return '';
    }
    return p.type === 'list' ? listToText(p.default) : String(p.default);
  }

  protected setDefault(i: number, text: string): void {
    const p = this.params()[i];
    let value: unknown;
    if (text.trim() !== '') {
      value =
        p.type === 'list'
          ? this.items(text)
          : p.type === 'int' && /^-?\d+$/.test(text.trim())
            ? Number(text)
            : text;
    }
    this.patchParam(i, { default: value });
  }

  protected addParam(): void {
    this.def.update((d) => ({
      ...d,
      parameters: [...(d.parameters ?? []), { name: `param_${(d.parameters ?? []).length + 1}`, type: 'string' }],
    }));
  }

  protected removeParam(i: number): void {
    this.def.update((d) => ({ ...d, parameters: (d.parameters ?? []).filter((_, j) => j !== i) }));
  }

  protected patchStep(i: number, p: Partial<StepDef>): void {
    this.def.update((d) => {
      const steps = [...d.steps];
      steps[i] = { ...steps[i], ...p };
      return { ...d, steps };
    });
  }

  protected setKind(i: number, kind: string): void {
    this.patchStep(i, { kind, action: defaultAction(kind) });
  }

  protected fieldsOf(kind: string): readonly { key: string; kind: FieldKind }[] {
    return ACTION_FIELDS[kind as ActionKind] ?? [];
  }

  protected fieldText(s: StepDef, key: string, kind: FieldKind): string {
    const v = s.action[key];
    switch (kind) {
      case 'list':
        return listToText(v);
      case 'map':
        return mapToText(v);
      case 'rules':
        return rulesToText(v);
    }
    return v === undefined ? '' : String(v);
  }

  protected setField(i: number, key: string, kind: FieldKind, value: string | boolean): void {
    let v: unknown = value;
    if (typeof value === 'string') {
      switch (kind) {
        case 'list':
          v = textToList(value);
          break;
        case 'map':
          v = textToMap(value);
          break;
        case 'rules':
          v = textToRules(value);
          break;
        case 'number':
          v = /^\d+$/.test(value.trim()) ? Number(value) : value.trim() || undefined;
          break;
      }
    }
    const action = { ...this.def().steps[i].action };
    if (v === undefined || (Array.isArray(v) && v.length === 0 && kind !== 'list')) {
      delete action[key];
    } else {
      action[key] = v;
    }
    this.patchStep(i, { action });
  }

  protected hasFamily(s: StepDef, fam: string): boolean {
    return s.when?.facts?.['os_family']?.includes(fam) ?? false;
  }

  protected toggleFamily(i: number, fam: string, on: boolean): void {
    const s = this.def().steps[i];
    const cur = new Set(s.when?.facts?.['os_family'] ?? []);
    if (on) {
      cur.add(fam);
    } else {
      cur.delete(fam);
    }
    const facts = { ...(s.when?.facts ?? {}), os_family: [...cur] };
    this.patchStep(i, { when: { ...s.when, facts } });
  }

  protected setWhenParam(i: number, name: string): void {
    const s = this.def().steps[i];
    this.patchStep(i, { when: { ...s.when, param: name || undefined } });
  }

  protected addStep(): void {
    this.def.update((d) => ({
      ...d,
      steps: [
        ...d.steps,
        { id: `schritt-${d.steps.length + 1}`, name: '', kind: 'service', action: defaultAction('service') },
      ],
    }));
  }

  protected removeStep(i: number): void {
    this.def.update((d) => ({ ...d, steps: d.steps.filter((_, j) => j !== i) }));
  }

  protected moveStep(i: number, dir: -1 | 1): void {
    this.def.update((d) => {
      const steps = [...d.steps];
      const j = i + dir;
      [steps[i], steps[j]] = [steps[j], steps[i]];
      return { ...d, steps };
    });
  }

  /** Switches between form and JSON; invalid JSON keeps the JSON view open. */
  protected switchView(next: string): void {
    if (next === this.view()) {
      return;
    }
    if (next === 'json') {
      this.json.set(definitionJson(this.def()));
      this.jsonError.set('');
      this.view.set('json');
      return;
    }
    if (this.applyJson()) {
      this.view.set('form');
    } else {
      // Revert the tab group's model directly so the JSON tab stays active without unmounting the editor.
      this.tabGroup()?.value.set('json');
    }
  }

  private applyJson(): boolean {
    try {
      this.def.set(parseDefinition(this.json()));
      this.jsonError.set('');
      return true;
    } catch (err) {
      this.jsonError.set(err instanceof Error ? err.message : String(err));
      return false;
    }
  }

  protected copy(): void {
    this.def.update((d) => ({ ...d, name: `${d.name}-kopie`.slice(0, 63), title: `${d.title} (Kopie)` }));
    this.builtin.set(false);
    this.editingId.set('');
  }

  protected async save(): Promise<void> {
    if (this.view() === 'json' && !this.applyJson()) {
      return;
    }
    const gen = this.loadGen;
    this.saving.set(true);
    this.error.set(undefined);
    try {
      const body = definitionJson(this.def());
      const id = this.editingId();
      const p = id ? await this.api.updatePlaybook(id, body) : await this.api.createPlaybook(body);
      if (gen !== this.loadGen) {
        return;
      }
      this.toast.success(this.E.gespeichert(p.title));
      await this.router.navigate(['/playbooks']);
    } catch (err) {
      if (gen !== this.loadGen) {
        return;
      }
      this.error.set(apiError(err));
    } finally {
      if (gen === this.loadGen) {
        this.saving.set(false);
      }
    }
  }
}
