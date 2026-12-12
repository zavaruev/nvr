import React from 'react';
import { Alert } from 'react-native';
import renderer, { act, type ReactTestInstance } from 'react-test-renderer';

/**
 * Экран охраны: состояние видно, режим переключается, журнал на месте.
 *
 * Тест держит три места, где ошибка не видна глазом: подтверждение перед
 * переключением (без него случайное нажатие снимает охрану), передача
 * причины в журнал и автор записи — сервер отдаёт «user:<uuid>», а имя
 * лежит отдельным полем.
 */

const overview = {
  state: {
    mode_code: 'disarmed',
    changed_at: '2026-12-11T14:48:01+03:00',
    changed_by: 'user:91ffdea6-5ac0-4e8a-bd78-089228573f5e',
    reason: '',
  },
  modes: [
    { code: 'disarmed', name: 'Снято с охраны', level: 'silent', system: true },
    { code: 'perimeter', name: 'Периметр', level: 'notify', system: true },
    { code: 'full', name: 'Полная охрана', level: 'alarm', system: true },
  ],
  armed_camera_ids: [],
};

const log = [
  {
    id: 10,
    mode_code: 'perimeter',
    previous: 'disarmed',
    changed_by: 'user:91ffdea6-5ac0-4e8a-bd78-089228573f5e',
    changed_by_name: 'admin',
    reason: 'ушли из дома',
    changed_at: '2026-12-11T14:44:01+03:00',
  },
  {
    id: 9,
    mode_code: 'full',
    previous: 'perimeter',
    changed_by: 'schedule',
    reason: 'расписание: full',
    changed_at: '2026-12-11T23:00:00+03:00',
  },
];

// Клиент создаётся один раз: новый объект на каждый вызов useApp
// пересоздаёт load и уводит тест в бесконечный ре-рендер.
const mockClient = {
  getSecurityOverview: jest.fn(),
  setSecurityMode: jest.fn(),
  listSecurityLog: jest.fn(),
};

jest.mock('../src/state/AppContext', () => ({
  useApp: () => ({ client: mockClient, baseUrl: 'http://server:8080', token: 't' }),
}));

jest.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string, opts?: Record<string, unknown>) => (opts ? `${key} ${JSON.stringify(opts)}` : key) }),
}));

import SecurityScreen from '../src/screens/SecurityScreen';

jest.setTimeout(30000);

/** Ждёт, пока компонент дорисуется после загрузки данных. */
async function flush() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
}

/** Собирает весь видимый текст дерева: так проверяются подписи на экране. */
function textOf(node: unknown): string {
  if (node == null) return '';
  if (typeof node === 'string') return node;
  if (Array.isArray(node)) return node.map(textOf).join('');
  const item = node as { children?: unknown };
  return textOf(item.children);
}

/** Находит нажимаемый элемент по подписи внутри него. */
function pressableByText(
  root: ReactTestInstance,
  label: string,
): ReactTestInstance {
  const found = root.findAll(
    (node) =>
      // Сравнение через String: тип элемента в @types объявлен узким
      // союзом строк, и прямое сравнение с 'Text' не проходит проверку.
      String(node.type) === 'Text' &&
      textOf(node.props.children).trim() === label,
  );
  let node: ReactTestInstance | null = found[0] ?? null;
  while (node && typeof node.props?.onPress !== 'function') {
    node = node.parent as ReactTestInstance | null;
  }
  if (!node) throw new Error(`кнопка «${label}» не найдена`);
  return node;
}

describe('SecurityScreen', () => {
  beforeEach(() => {
    mockClient.getSecurityOverview.mockReset().mockResolvedValue(overview);
    mockClient.listSecurityLog.mockReset().mockResolvedValue(log);
    mockClient.setSecurityMode.mockReset().mockResolvedValue({
      ...overview,
      state: { ...overview.state, mode_code: 'perimeter' },
    });
  });

  it('показывает режим, число камер и журнал с именами', async () => {
    let tree!: renderer.ReactTestRenderer;
    await act(async () => {
      tree = renderer.create(<SecurityScreen onBack={() => {}} />);
    });
    await flush();

    const text = textOf(tree.toJSON());
    expect(text).toContain('Снято с охраны');
    expect(text).toContain('armedCameras');
    // Имя автора вместо «user:<uuid>» и подпись расписания.
    expect(text).toContain('admin');
    expect(text).toContain('bySchedule');
    expect(text).toContain('ушли из дома');
  });

  it('переключает режим только после подтверждения и передаёт причину', async () => {
    const alerts: Array<{ buttons?: Array<{ text?: string; onPress?: () => void }> }> = [];
    const alertSpy = jest
      .spyOn(Alert, 'alert')
      .mockImplementation(((_title: string, _msg?: string, buttons?: unknown) => {
        alerts.push({ buttons: buttons as never });
      }) as never);

    let tree!: renderer.ReactTestRenderer;
    await act(async () => {
      tree = renderer.create(<SecurityScreen onBack={() => {}} />);
    });
    await flush();

    // Причина набирается в поле на экране, а не в диалоге.
    const input = tree.root.findAll(
      (node) => node.type === ('TextInput' as never),
    )[0];
    await act(async () => {
      input.props.onChangeText('ушли из дома');
    });

    const button = pressableByText(tree.root, 'Периметр');
    await act(async () => {
      button.props.onPress();
    });

    // Без нажатия «Переключить» в диалоге режим не меняется.
    expect(mockClient.setSecurityMode).not.toHaveBeenCalled();
    expect(alerts).toHaveLength(1);

    const confirm = alerts[0].buttons?.find((b) => b.text === 'security.confirm');
    await act(async () => {
      confirm?.onPress?.();
    });

    expect(mockClient.setSecurityMode).toHaveBeenCalledWith('perimeter', 'ушли из дома');
    alertSpy.mockRestore();
  });
});
