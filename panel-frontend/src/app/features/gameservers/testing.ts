import { create } from '@bufbuild/protobuf';
import {
  GameserverInstanceSchema,
  GameserverInstanceState,
  GameserverRunStatus,
  GameserverSettingSchemaSchema,
  GameserverSettingType,
  GameserverTemplateSchema,
  type GameserverInstance,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';

/** The Minecraft template as the panel reports it (shortened). */
export function testTemplate(
  overrides: Partial<Omit<GameserverTemplate, '$typeName'>> = {},
): GameserverTemplate {
  const s = (o: Parameters<typeof create<typeof GameserverSettingSchemaSchema>>[1]) =>
    create(GameserverSettingSchemaSchema, o);
  return create(GameserverTemplateSchema, {
    id: 'minecraft-java',
    name: 'Minecraft (Java Edition)',
    description: 'Official server',
    installer: 'minecraft',
    console: 'rcon',
    playersSupported: true,
    defaultVersion: 'latest',
    versionLabel: 'Minecraft version',
    minMemoryMb: 2048,
    settings: [
      s({
        key: 'eula',
        label: 'EULA',
        type: GameserverSettingType.ENUM,
        options: ['true'],
        required: true,
      }),
      s({
        key: 'motd',
        label: 'MOTD',
        type: GameserverSettingType.STRING,
        defaultValue: 'Hello',
        maxLength: 59,
      }),
      s({
        key: 'max_players',
        label: 'Max',
        type: GameserverSettingType.INT,
        defaultValue: '20',
        min: 1n,
        max: 500n,
      }),
      s({ key: 'port', label: 'Port', type: GameserverSettingType.PORT, defaultValue: '25565' }),
      s({
        key: 'rcon_password',
        label: 'RCON',
        type: GameserverSettingType.SECRET,
        minLength: 12,
        maxLength: 64,
      }),
      s({ key: 'pvp', label: 'PvP', type: GameserverSettingType.BOOL, defaultValue: 'true' }),
      s({
        key: 'level_name',
        label: 'World',
        type: GameserverSettingType.STRING,
        defaultValue: 'world',
        immutable: true,
        pattern: '^[A-Za-z0-9_-]{1,32}$',
      }),
    ],
    ...overrides,
  });
}

/** An installed, running instance. */
export function testInstance(
  overrides: Partial<Omit<GameserverInstance, '$typeName'>> = {},
): GameserverInstance {
  return create(GameserverInstanceSchema, {
    id: 'gs-1',
    serverId: 'srv-1',
    serverName: 'game-01',
    name: 'mc1',
    templateId: 'minecraft-java',
    templateName: 'Minecraft (Java Edition)',
    gameVersion: '1.21.4',
    state: GameserverInstanceState.INSTALLED,
    status: GameserverRunStatus.RUNNING,
    ports: [{ name: 'game', protocol: 'tcp', port: 25565 }],
    settings: {
      eula: 'true',
      motd: 'Hi',
      max_players: '20',
      port: '25565',
      pvp: 'true',
      level_name: 'world',
    },
    secretKeys: ['rcon_password'],
    playersKnown: true,
    playersOnline: 3,
    playersMax: 20,
    installedBuild: '1.21.4',
    version: 4,
    serverConnected: true,
    ...overrides,
  });
}
