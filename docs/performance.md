# Чтение схемы зала: фактический план PostgreSQL

Запрос возвращает схему одного мероприятия, публичную занятость и только собственные идентификаторы зрителя. Его исходник — константа [`booking.SeatsQuery`](../internal/booking/postgres.go). Ниже измерен этот запрос без изменения условий или отключения методов планировщика.

## Воспроизведение

Поднимите отдельную тестовую БД согласно [README](../README.md), установите `TEST_DATABASE_URL` и выполните из корня репозитория:

```sh
psql "$TEST_DATABASE_URL" -X -v ON_ERROR_STOP=1 -f scripts/performance.sql
```

Нужен клиент `psql` и право создавать схему в **тестовой** БД. [`scripts/performance.sql`](../scripts/performance.sql) создаёт `seat_booking_perf`, применяет настоящую миграцию `001_booking.sql`, загружает данные, выполняет `ANALYZE`, печатает размеры таблиц и `EXPLAIN (ANALYZE, BUFFERS)`, затем делает `ROLLBACK`. Все действия проходят в одной транзакции. Существующие схемы и данные не удаляются; если имя схемы уже занято, скрипт останавливается. При разрыве соединения незавершённая транзакция также откатывается.

## Данные и окружение

Измерение выполнено 29 ноября 2026 года на PostgreSQL 17.12, `postgres:17-alpine`, x86-64, в локальном Docker. Это один запуск после загрузки данных и `ANALYZE`, с уже прогретыми страницами в shared buffers. Цифры описывают SQL внутри БД, без HTTP, сериализации JSON и сетевой задержки. Это не замер предельной пропускной способности.

| Таблица | Строки | Данные (heap) | Индексы | Полный размер |
| --- | ---: | ---: | ---: | ---: |
| `events` | 100 | 8 KiB | 16 KiB | 32 KiB |
| `event_seats` | 10 000 | 512 KiB | 568 KiB | 1 112 KiB |
| `demo_sessions` | 10 000 | 440 KiB | 392 KiB | 856 KiB |
| `holds` | 108 000 | 12 MiB | 12 MiB | 24 MiB |

Размеры PostgreSQL округляет; полный размер включает служебные объекты. У каждого мероприятия 100 кресел. В истории — 100 000 записей `expired`, по десять на кресло. Ещё 8 000 записей входят в частичный индекс: 5 000 `confirmed`, 2 000 действующих `held`, 1 000 просроченных записей со всё ещё сохранённым статусом `held`.

Для мероприятия №42 результат содержит 100 кресел: 50 `confirmed`, 20 `held`, 30 `available`. Десять из тридцати свободных кресел имеют логически истёкшие брони. UUID зрителя соответствует креслу 4151 и вычисляется как `md5('session-4151')::uuid`; это воспроизводимые тестовые данные, а не способ создавать сессии в приложении.

## SQL

`$1` — ID мероприятия, `$2` — UUID зрителя либо `NULL`. В скрипте запрос выполняется через `PREPARE`/`EXECUTE` с аргументами `42` и `md5('session-4151')::uuid`.

```sql
WITH moment AS MATERIALIZED (SELECT clock_timestamp() AS server_time)
SELECT e.id, e.title, moment.server_time,
       s.id, s.row_label || s.seat_no::text AS label,
       COALESCE(h.status, 'available') AS status,
       COALESCE(h.session_id = $2::uuid, false) AS mine,
       CASE WHEN h.session_id = $2::uuid AND h.status = 'held' THEN h.id::text END AS hold_id,
       CASE WHEN h.session_id = $2::uuid AND h.status = 'held' THEN h.expires_at END AS expires_at,
       CASE WHEN h.session_id = $2::uuid AND h.status = 'confirmed' THEN h.ticket_id::text END AS ticket_id
FROM events e
CROSS JOIN moment
LEFT JOIN event_seats s ON s.event_id = e.id
LEFT JOIN holds h ON h.seat_id = s.id
    AND h.status IN ('held', 'confirmed')
    AND (h.status = 'confirmed' OR h.expires_at > moment.server_time)
WHERE e.id = $1
ORDER BY s.row_label, s.seat_no;
```

Один SQL-оператор использует один снимок данных. `MATERIALIZED` вычисляет `clock_timestamp()` один раз, поэтому `server_time` и граница доступности одинаковы для всех кресел ответа. Условие `expires_at > server_time` означает, что ровно на границе срока неподтверждённая бронь уже не соединяется с креслом, и `COALESCE` возвращает `available`.

## Измеренный план

Полный неизменённый вывод, включая загрузку, размеры и план: [`performance-plan.txt`](performance-plan.txt). Основные узлы:

```text
Sort (actual time=0.282..0.287 rows=100 loops=1)
  Sort Key: s.row_label, s.seat_no
  Sort Method: quicksort  Memory: 34kB
  Buffers: shared hit=285
  CTE moment
    Result (actual time=0.001..0.001 rows=1 loops=1)
  Nested Loop Left Join (actual time=0.087..0.232 rows=100 loops=1)
    Join Filter: ((h.status = 'confirmed') OR (h.expires_at > moment.server_time))
    Rows Removed by Join Filter: 10
    Nested Loop
      CTE Scan on moment (rows=1 loops=1)
      Nested Loop Left Join
        Seq Scan on events e (rows=1 loops=1)
          Filter: (id = 42)
          Rows Removed by Filter: 99
          Buffers: shared hit=1
        Bitmap Heap Scan on event_seats s (rows=100 loops=1)
          Recheck Cond: (event_id = 42)
          Heap Blocks: exact=1
          Buffers: shared hit=4
          Bitmap Index Scan on event_seats_event_id_row_label_seat_no_key
            Index Cond: (event_id = 42)
    Index Scan using holds_one_active_per_seat on holds h
      Index Cond: (seat_id = s.id)
      actual time=0.001..0.001 rows=1 loops=100
      Buffers: shared hit=280
Planning Time: 0.798 ms
Execution Time: 0.366 ms
```

Это сокращённая запись дерева; стоимости, все времена и все буферы сохранены в полном файле.

* `events`: планировщик просмотрел 100 строк маленькой таблицы, отбросив 99. Одна страница дешевле дополнительных переходов по первичному индексу.
* `event_seats`: индекс уникальности `(event_id, row_label, seat_no)` нашёл ровно 100 кресел мероприятия; heap scan прочитал одну страницу с ними. Остальные 9 900 кресел не сканировались.
* `holds`: частичный индекс `holds_one_active_per_seat` получил 100 точечных поисков, по одному на кресло. На этих данных он находит 80 записей, из них условие времени исключает 10. Исторические 100 000 `expired` отсутствуют в этом индексе и не читаются данным соединением. `rows=1 loops=100` в текстовом плане — округлённое среднее на проход, а не доказательство наличия 100 броней; точные 80 известны из набора данных.
* Сортировка 100 кресел занимает 34 KiB памяти. Общие `shared hit=285` — обращения к страницам буфера, включая повторные, а не число уникальных страниц или строк. Дисковые чтения `shared read` в этом запуске отсутствуют.

Дополнительный индекс не предлагается: существующие ограничения уже обеспечивают доступ по мероприятию и по действующей записи кресла. Частичный индекс одновременно поддерживает целостность и исключает историю из поиска. На больших залах, другом распределении данных, холодном кеше или ином оборудовании план и время нужно измерять заново; этот результат не переносится на них автоматически.
