# llm-bridge — заметки для агента

OpenAI-совместимый бэкенд `/v1/chat/completions` на `:8765` для Quasar Bridge
на Яндекс.Станции. Один файл `main.go`, Go, без зависимостей кроме stdlib.

## Запуск / рестарт / проверка

```powershell
go build -o llm-bridge.exe .
powershell -NoProfile -ExecutionPolicy Bypass -File run\restart-bridge.ps1   # стоп+старт, печатает pid
curl http://localhost:8765/healthz
```

Логи: `bridge.log` (stdout, все req=… / ответы / ошибки), `bridge.err`.
Фикстуры для ручных тестов: `run\fixture-question.json`, `run\fixture-telegram.json`
(`curl -X POST :8765/v1/chat/completions -d @run\fixture-question.json`).

## Архитектура (актуальная)

```
Quasar (192.168.1.150) → POST :8765
  ├─ classify-запрос (route-литералы в messages) → opencode run | devin -p fallback → {"route":"…"}
  └─ обычный вопрос → `paseo send <voiceAgent> --behavior interrupt` → ответ из `paseo logs --json`
       └─ ответ начинается с TG_SEND: → payload в Bot API → колонке "Отправлено."
```

- Голосовая сессия — **персистентный Paseo-агент** в воркспейсе
  `C:\OSPanel\domains\Golang\voice-agent` (workspace id `wks_b080f9f7ce6d8e09`),
  провайдер `devin/swe-2-flash-medium`, режим `ask`. Контракт ассистента —
  `voice-agent\AGENTS.md` (стиль, TG_SEND, быстрые маршруты fetch).
- `run\voice-agent.id` хранит agent id; пересоздание автоматическое при смерти
  сессии и при простое > `VOICE_IDLE_TTL` (30 мин). **mtime файла = время
  последней активности** — не храни в нём ничего кроме id.
- При каждом создании нового voice-агента в фоне идёт `sweepVoiceAgents`:
  `paseo ls --global --all --label source=voice` → `paseo delete` всем кроме
  свежего (и только с cwd = voice-workspace). Чистит сирот recreate-пути и
  зомби после падений — иначе в UI копятся мёртвые карточки Voice-assistant.
- Дочерним `paseo`-вызовам вычищаются `PASEO_AGENT_ID`/`PASEO_WORKSPACE_ID` —
  иначе демон доставляет промпты как agent-messages. Не убирай это из `paseoCmd`.
- `--behavior interrupt` обязателен: без него send **встраивается** в ещё
  выполняющийся turn (steer), и вопрос тонет в зависшем ресёрче.
- Классификаторные запросы НЕ должны попадать в голосовую сессию — они цитируют
  фразу пользователя и засоряют контекст. `CLASSIFIER_ENABLED=false` → fallback
  `devin -p` во временной папке.
- «повтори»-семейство (точное совпадение фразы, список `REPEAT_PHRASES`)
  шорткатится до `askVoice`: `repeatReply` отдаёт дословно последний
  `assistant_message` из `paseo logs` — без turn'а, иначе агент перегенерирует
  другой текст. Если последний `user_message` ещё без ответа (orphan-turn
  варится) — ждёт его до 50с (`repeatWaitMax`). `voiceStale` там нарочно нет:
  повтор старого ответа валиден, пока агент жив daemon-side.

	## Telegram

- Токен/чат — `BOT_TOKEN`/`BOT_ID` в `run\secrets.ps1` (dot-source из
  `start-bridge.ps1`). **Файл в .gitignore, секреты в tracked-файлы не писать.**
- Модель помечает пересылку маркером `TG_SEND:` — себе — или `TG_SEND_TO <имя>:` —
  контакту (контракт в voice-agent\AGENTS.md), мост шлёт `sendMessage`.
  Regex-разбора фраз больше нет — намерение решает модель.
- Контакты — `run\tg-contacts.json` (gitignored, `TG_CONTACTS_FILE`): имя →
  chat_id. Наполняет getUpdates-поллер (long-poll, offset только в памяти —
  рестарт перечитывает ~24ч бэклога и переучивает): регистрирует
  first_name/username всех, кто писал боту в личку; склонения — ручные
  алиасы-ключи на тот же id. Неизвестное имя → «Не знаю контакт …», не шлём.
  Поллер владеет очередью updates — ручной getUpdates отдаст пусто, отладка
  по `bridge.log` (`tg: contact …`).
- Dedup: `lastSent[ip|chatID]` 10 мин — повтор payload → «Уже отправлено.» (quasar по
  голой «спроси нейросеть» переотправляет прошлый вопрос — закрывает дыру).
- Отмена/таймаут голосового запроса НЕ убивает пересылку: `watchLateMarker`
  досматривает orphan-turn до 6 мин (полл `lastAssistant` раз в 10 с,
  baseline = id последнего assistant_message до send) и всё равно шлёт
  payload. Quasar отдаёт дедлайн ~64 с — turn'ы часто переживают клиента.
  По TTL: если последний user_message всё ещё наш (никто не перехватил
  сессию) — `paseo stop` добивает зависший turn; новый user_message =
  живой вопрос, его не трогаем.
- `api.telegram.org` напрямую с этой машины мёртв (DPI): идёт через
  `HTTPS_PROXY=http://127.0.0.1:1080` (Shadowsocks.exe; `ProxyFromEnvironment`).
  Туннель флапает → `sendTelegram` ретраит транспортные ошибки до 4 раз.
  `sendTelegramOnce` убирает URL из url.Error — иначе токен светится в логе.
- Если ТГ массово умирает — сначала проверить жив ли апстрим ss
  (`curl -x http://127.0.0.1:1080 https://www.google.com`), а не код моста.

## Quasar на колонке

См. раздел «Конфиг Quasar на колонке» в README — SSH `root@192.168.1.150 -p 2222`,
конфиг в `/data/opt/quasar-bridge/`, `app/control.sh restart`. Важные факты:

- Голая «спроси нейросеть» — команда ПОВТОРА прошлого вопроса внутри quasar,
  до моста не доходит. Вопрос передаётся в той же фразе.
- Триггер голосовой сессии — семейство «нейросеть» (с 2026-11-18; «пасео»
  выпилено — ASR писал его «пассио»/«пасе» и не ловил). `neiroset_call`
  (`contains_any` стемы) + `neiroset_short` (boundary-regex). `routing.rules`
  и `llm_strip_prefixes` — ДВА списка: правило ловит подстроку, стрип режет
  только префикс; вариант ASR должен быть в обоих. Стрип требует restart.
- `ии`/`искин` — ТОЛЬКО в boundary-регексе `neiroset_short`, НЕ в
  `contains_any`: «ии» — хвост слов «акции», «функции», «позиции», они
  улетали бы в llm. Проверка маршрутов — `run\quasar-routetest.txt`
  (`type … | ssh -p 2222 root@192.168.1.150`; env через `set -a` —
  в `runtime.env` нет export'ов).

## Quirks этой машины

- **LAN-IP машины плавает (DHCP).** `QUASAR_LLM_BASE_URL` в
  `/data/opt/quasar-bridge/runtime.env` на станции хардкодит IP этого ПК.
  Симптом: «нейросеть» молчит («Сейчас не получилось получить ответ локальной
  модели» в conversations.jsonl), а bridge.log пуст — запросы уходят на старый
  IP. Диагноз: `ipconfig` vs `grep BASE_URL runtime.env`; фикс — sed замены IP
  + `app/control.sh restart`. Случай 16.12.2026: .189 → .199. Долговременный
  фикс — DHCP-reservation на роутере.
- Бинарь — `llm-bridge2.exe`, НЕ `llm-bridge.exe`: в фаерволе есть
  program-bound BLOCK-правила «llm-bridge» (TCP+UDP, Private+Public) — след
  нажатого «Отмена» в окне Windows Security Alert (12.12.2026). Block по
  программе бьёт allow-правило `devin-llm-bridge` (порт 8765), симптом —
  колонка/другие хосты не достукиваются до :8765, локально всё работает.
  Переименование бинаря обходит block, порт-правило без program-фильтра
  пропускает. Чистый фикс — из-под админа:
  `netsh advfirewall firewall delete rule name="llm-bridge"`, тогда можно
  вернуть старое имя. Аналогичные block-правила есть у paseo.exe, node.exe,
  caddy.exe и др. — если «вдруг порт не пробрасывается», смотри сюда первым.
- Шелл глючит на длинных/кавычковых командах и `$_` → сложные команды писать в
  `run\*.ps1` и звать `powershell -File` (`powershell -Command "…"` в этом
  окружении вообще не исполняется — только -File). `tail`, `head`, heredoc — нет.
- `findstr` с несколькими паттернами ругается — по одному или PowerShell.
- `paseo send` из-под paseo-агента = agent-message (см. выше про env).
- `paseo` — `.cmd`-обёртка над `Paseo.exe`: `exec.CommandContext` убивает
  только cmd.exe, Paseo.exe сиротеет и держит stdout-pipe — `Output()`
  висит мимо дедлайна (реальный кейс: «aborted» писался через 5+ мин).
  `paseoCmd` ждёт `Wait()` в горутине и при ctx сносит дерево
  `taskkill /T /F /PID` — не возвращай CommandContext.
- Тесты гипотез: сначала спросить у пользователя предсказание (см. его AGENTS.md).

## Что нельзя ломать

- `TTS_PREFIX` дописывается к ответу — колонка озвучивает только его хвост.
- Режим сессии `ask`: любой exec-промпт = мёртвый голосовой turn.
  AGENTS.md запрещает Shell — держать этот запрет; permission-диалогов
  в голосе быть не должно.
- Мьютекс `b.mu` — одна голосовая очередь; не распараллеливать askVoice.
