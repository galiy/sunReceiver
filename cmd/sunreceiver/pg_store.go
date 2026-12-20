// sunReceiver
// Copyright (C) 2026  Aleksandr Galinskii
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgStore — persistent-хранилище исторических данных в PostgreSQL.
//
// Хранит ТОЛЬКО усреднённые 5-минутные точки (avgStep): сырые
// снимки живут в Redis (за последние 2 календарных суток), а в PG пишутся
// накопленные за каждые 5 минут средние (см. accumulator.go). Данные старше
// двух календарных суток хранятся в PG вечно и читаются дашбордом, когда
// запрошенный период выходит за окно удержания Redis.
type pgStore struct {
	pool *pgxpool.Pool
	ctx  context.Context
}

// pgStatementTimeout — серверный лимит на одно SQL-выражение для всех
// соединений пула: «повисший» PG (черная дыра) не должен копить зависшие
// горутины/соединения (каждый averageBucket — своя горутина).
const pgStatementTimeout = "15s"

// pgOpenRetryMin/Max — паузы между попытками подключения к PG при старте.
// Если PostgreSQL ещё поднимается (например, после перезагрузки сервера),
// сервис не остаётся без PG-хранилища навсегда: ждём его готовности с
// нарастающей паузой. После успешного открытия пул pgxpool сам переподключается
// при перезапуске PostgreSQL (используется на каждую операцию заново).
const (
	pgOpenRetryMin = time.Second
	pgOpenRetryMax = 30 * time.Second
)

// pgErrRetryable — временная ли ошибка PostgreSQL: недоступность/перезапуск
// сервера (SQLSTATE 08xxx/57Pxx), нехватка ресурсов (53xxx), транзакционные
// конфликты/блокировки (40xxx) и ошибки «объект не в нужном состоянии» (55xxx).
// Детерминированные ошибки схемы/прав (42xxx, 42601 и т.п.) не ретраятся.
func pgErrRetryable(err error) bool {
	if err == nil {
		return false
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		for _, p := range []string{"08", "53", "57", "40", "55"} {
			if strings.HasPrefix(pe.Code, p) {
				return true
			}
		}
		return false
	}
	// Сетевые/IO-ошибки и таймауты (не PgError) — временные.
	return true
}

// openPG открывает пул соединений PostgreSQL и применяет схему + миграцию.
// ctx — рабочий контекст операций пула (в shutdown — stopCtx, чтобы in-flight
// PG-запросы отменялись, а не висели до серверного statement_timeout) и он же
// используется для ожидания подключения (совместимая обёртка для тестов).
func openPG(ctx context.Context, dsn string) (*pgStore, error) {
	return openPGWithConnectCtx(ctx, ctx, dsn)
}

// openPGWithConnectCtx — как openPG, но контекст ожидания готовности PG
// (connectCtx) отделён от рабочего контекста стора (opCtx): отмена connectCtx
// после успешного подключения не должна отменять последующие операции PG.
// Временные ошибки соединения/готовности PG (например, СУБД ещё стартует после
// перезагрузки) ретраятся с нарастающей паузой до успеха или отмены connectCtx;
// детерминированные ошибки схемы/прав сразу возвращаются как ошибка.
func openPGWithConnectCtx(opCtx, connectCtx context.Context, dsn string) (*pgStore, error) {
	ctxBg := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("pg config: %w", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET statement_timeout = '"+pgStatementTimeout+"'")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctxBg, cfg)
	if err != nil {
		return nil, fmt.Errorf("pg pool: %w", err)
	}
	// На время подключения/инициализации схемы контекст стора — connectCtx,
	// чтобы ожидание и ensureSchema прерывались сигналом/таймаутом.
	s := &pgStore{pool: pool, ctx: connectCtx}
	delay := pgOpenRetryMin
	for attempt := 1; ; attempt++ {
		if cerr := connectCtx.Err(); cerr != nil {
			pool.Close()
			return nil, cerr
		}
		// Ограничение по времени на Ping: мёртвый/фильтруемый хост не должен
		// блокировать попытку на время TCP-ретрансмитов (~2 мин).
		pingCtx, cancel := context.WithTimeout(connectCtx, 5*time.Second)
		err = pool.Ping(pingCtx)
		cancel()
		if err == nil {
			err = s.ensureSchema()
		}
		if err == nil {
			s.ctx = opCtx
			if attempt > 1 {
				log.Printf("pg: соединение установлено (попытка %d)", attempt)
			}
			return s, nil
		}
		if cerr := connectCtx.Err(); cerr != nil {
			pool.Close()
			return nil, cerr
		}
		if !pgErrRetryable(err) {
			pool.Close()
			return nil, err
		}
		log.Printf("pg: попытка подключения %d: %v — повтор через %s", attempt, err, delay)
		t := time.NewTimer(delay)
		select {
		case <-connectCtx.Done():
			t.Stop()
			pool.Close()
			return nil, connectCtx.Err()
		case <-t.C:
		}
		delay *= 2
		if delay > pgOpenRetryMax {
			delay = pgOpenRetryMax
		}
	}
}

// ensureSchema создаёт схему и таблицу усреднённых точек (идемпотентно).
func (s *pgStore) ensureSchema() error {
	_, err := s.pool.Exec(s.ctx, `CREATE SCHEMA IF NOT EXISTS sunreceiver;`)
	if err != nil {
		return fmt.Errorf("pg schema: %w", err)
	}
	// Таблица посуточных тарифных значений электросчётчика DDS238.
	if err := ensureMeterTariffSchema(s); err != nil {
		return fmt.Errorf("pg meter tariff schema: %w", err)
	}
	// Партиционированные колоночные таблицы 5-минутных средних (все устройства).
	if err := s.ensureAvgSchema(); err != nil {
		return fmt.Errorf("pg averages_r schema: %w", err)
	}
	if err := ensureDts017TariffSchema(s); err != nil {
		return fmt.Errorf("pg dts017m tariff schema: %w", err)
	}
	// Журнал переключений реле гаража (бессрочно, график /garage).
	if err := ensureGarageSchema(s); err != nil {
		return fmt.Errorf("pg garage schema: %w", err)
	}
	// История ошибок ВСЕХ устройств (инверторы/МАП/счётчик/BMS26/CE308/AGM):
	// запись — только при ПОЯВЛЕНИИ ошибки (переход «не было → есть»); в пределах
	// суток (MSK) одна строка на device/kind/code/текст, с числом повторов в msg.
	if _, err := s.pool.Exec(s.ctx, `
CREATE TABLE IF NOT EXISTS sunreceiver.device_errors (
	device text        NOT NULL,
	name   text        NOT NULL DEFAULT '',
	kind   text        NOT NULL DEFAULT '',
	code   text        NOT NULL DEFAULT '',
	msg    text        NOT NULL DEFAULT '',
	ts     timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (device, kind, code, ts)
);
CREATE INDEX IF NOT EXISTS device_errors_ts_idx ON sunreceiver.device_errors (ts);
ALTER TABLE sunreceiver.device_errors ADD COLUMN IF NOT EXISTS name text NOT NULL DEFAULT '';`); err != nil {
		return fmt.Errorf("pg device_errors schema: %w", err)
	}
	// Горизонт помесячных партиций *_r (текущий + следующий месяц); далее
	// поддерживается фоновым процессом (runAvgPartitionMaintenance).
	if err := s.ensureAvgPartitions(); err != nil {
		return fmt.Errorf("pg averages_r partitions: %w", err)
	}
	return nil
}

// pgExecer — общее для *pgxpool.Pool и pgx.Tx: Exec с CommandTag. Нужно, чтобы
// метод записи одной точки можно было вызвать и напрямую на пуле, и внутри
// транзакции (см. withTx, insertAverageBucket).
type pgExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// pgRetryBackoff — паузы между повторными попытками транзакционной записи бакета
// (см. retryPg): кратковременный сбой PG при 3 попытках (100/500/1000 мс) не
// оставляет «дыру» в ряде.
var pgRetryBackoff = [...]time.Duration{100 * time.Millisecond, 500 * time.Millisecond, time.Second}

// retryPg выполняет fn с повторными попытками (attempts раз), между ними — пауза
// из pgRetryBackoff. Применяется к транзакционной записи 5-минутного бакета:
// одноразовая горутина бакета не переписывается позже, поэтому одиночный сбой PG
// должен быть пережит повторной попыткой.
func retryPg(fn func() error, attempts int) error {
	return retryPgWithCtx(context.Background(), fn, attempts, true)
}

func retryPgCtx(ctx context.Context, fn func() error, attempts int) error {
	return retryPgWithCtx(ctx, fn, attempts, false)
}

// pgWriteFailed — была ошибка транзакционной записи в PG (нужен добор
// пропущенных агрегатов из Redis); поднимается retryPg и сбрасывается
// супервизором восстановления.
var pgWriteFailed atomic.Bool

func retryPgWithCtx(ctx context.Context, fn func() error, attempts int, markWriteFailure bool) error {
	var err error
	for i := 0; i < attempts; i++ {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err = fn(); err == nil {
			return nil
		}
		if i == attempts-1 {
			break
		}
		idx := i
		if idx >= len(pgRetryBackoff) {
			idx = len(pgRetryBackoff) - 1
		}
		if ctx != nil && ctx.Done() != nil {
			t := time.NewTimer(pgRetryBackoff[idx])
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		} else {
			time.Sleep(pgRetryBackoff[idx])
		}
	}
	if err != nil && markWriteFailure {
		pgWriteFailed.Store(true)
	}
	return err
}

// withTx выполняет fn на одной транзакции пула и коммитит её: весь набор точек
// одного бакета (или одного вызова для BMS) записывается атомарно — либо все,
// либо ничего. При ошибке транзакция откатывается.
func (s *pgStore) withTx(fn func(q pgExecer) error) error {
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(s.ctx)
}

// averagesAll возвращает 5-минутные точки за [start, end] по ВСЕМ устройствам:
// сетевые инверторы (deye/sofar, их таблицы) + обособленные DDS238/МАП/КЭС.
// Инверторным точкам проставляется Kind (deye/sofar), чтобы маршрутизация
// восстановления/накопителя знала марку. Общий sunreceiver.averages выведен из
// эксплуатации.
func (s *pgStore) averagesAll(start, end time.Time) ([]deviceSnapshot, error) {
	var snaps []deviceSnapshot
	for _, b := range []invBrand{deyeBrand, sofarBrand} {
		pts, err := s.invAverages(b, start, end)
		if err != nil {
			return nil, err
		}
		for i := range pts {
			pts[i].Kind = b.name
		}
		snaps = append(snaps, pts...)
	}
	if ds, derr := s.Dds238Averages(start, end); derr == nil {
		snaps = append(snaps, ds...)
	}
	if ms, merr := s.MapAverages(start, end); merr == nil {
		snaps = append(snaps, ms...)
	}
	if ks, kerr := s.KesAverages(start, end); kerr == nil {
		snaps = append(snaps, ks...)
	}
	return snaps, nil
}

// DeviceErrorRow — одна запись истории ошибок устройства.
type DeviceErrorRow struct {
	Device string    `json:"device"`
	Name   string    `json:"name,omitempty"`
	Kind   string    `json:"kind"`
	Code   string    `json:"code"`
	Msg    string    `json:"msg"`
	TS     time.Time `json:"ts"`
}

// InsertDeviceError записывает ошибку устройства (журнал device_errors):
// device — ключ устройства, kind — тип ("inverter"/"map"/"mppt"/"meter"/"ce308"/
// "bms"/"agm"/"garage"), code — код/категория, msg — текст. Вызывается только
// на переходе «ошибки не было → появилась».
func (s *pgStore) InsertDeviceError(device, kind, code, msg string, ts time.Time) error {
	return s.InsertDeviceErrorNamed(device, "", kind, code, msg, ts)
}

// deviceErrMSK — сутки журнала ошибок считаются по Москве.
var deviceErrMSK = time.FixedZone("MSK", 3*60*60)

const deviceErrCountPrefix = " (повторов за сутки: "

// splitDeviceErrMsg отделяет базовый текст ошибки от накопленного счётчика.
func splitDeviceErrMsg(msg string) (base string, count int) {
	base, count = msg, 1
	if !strings.HasSuffix(msg, ")") {
		return
	}
	i := strings.LastIndex(msg, deviceErrCountPrefix)
	if i < 0 {
		return
	}
	n, err := strconv.Atoi(msg[i+len(deviceErrCountPrefix) : len(msg)-1])
	if err != nil || n < 1 {
		return
	}
	return msg[:i], n
}

// deviceErrDayStart — начало текущих суток (MSK) для ts.
func deviceErrDayStart(ts time.Time) time.Time {
	y, m, d := ts.In(deviceErrMSK).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, deviceErrMSK).UTC()
}

// InsertDeviceErrorNamed — как InsertDeviceError, но с именем устройства
// (для сетевых инверторов: device=серийник, name=имя из API).
//
// В пределах одних суток (MSK) для одинаковых device/kind/code и одинакового
// текста ошибки держится ОДНА строка: вместо новой вставки обновляется найденная
// (ts = время последнего логирования, в msg — число повторов за сутки). Вызовы
// остаются прежними — только на переходе «ошибки не было → появилась»; на каждом
// опросе строка не обновляется.
func (s *pgStore) InsertDeviceErrorNamed(device, name, kind, code, msg string, ts time.Time) error {
	ts = ts.UTC()
	base := msg
	dayStart := deviceErrDayStart(ts)

	var oldTS time.Time
	var oldMsg string
	err := s.pool.QueryRow(s.ctx, `
SELECT ts, msg FROM sunreceiver.device_errors
WHERE device = $1 AND kind = $2 AND code = $3 AND ts >= $4
ORDER BY ts DESC LIMIT 1`, device, kind, code, dayStart).Scan(&oldTS, &oldMsg)
	switch {
	case err == nil:
		if oldBase, oldCount := splitDeviceErrMsg(oldMsg); oldBase == base {
			n := oldCount + 1
			newMsg := base + deviceErrCountPrefix + strconv.Itoa(n) + ")"
			tag, uerr := s.pool.Exec(s.ctx, `
UPDATE sunreceiver.device_errors
SET ts = $5, msg = $6, name = $2
WHERE device = $1 AND kind = $3 AND code = $4 AND ts = $7`,
				device, name, kind, code, ts, newMsg, oldTS)
			if uerr != nil {
				return fmt.Errorf("pg update device error %s: %w", device, uerr)
			}
			if tag.RowsAffected() > 0 {
				return nil
			}
		}
	case errors.Is(err, pgx.ErrNoRows):
		// за текущие сутки такой ошибки ещё не было — вставляем
	default:
		return fmt.Errorf("pg find device error %s: %w", device, err)
	}

	_, err = s.pool.Exec(s.ctx, `
INSERT INTO sunreceiver.device_errors (device, name, kind, code, msg, ts)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (device, kind, code, ts) DO NOTHING`,
		device, name, kind, code, base+deviceErrCountPrefix+"1)", ts)
	if err != nil {
		return fmt.Errorf("pg insert device error %s: %w", device, err)
	}
	return nil
}

// DeviceErrorSince сообщает, была ли уже запись (device,kind,code) начиная с since.
// Используется для временной дедупликации предупреждений BMS (Warn).
func (s *pgStore) DeviceErrorSince(device, kind, code string, since time.Time) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(s.ctx, `
SELECT EXISTS(
  SELECT 1 FROM sunreceiver.device_errors
  WHERE device = $1 AND kind = $2 AND code = $3 AND ts >= $4
)`, device, kind, code, since.UTC()).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("pg check device error %s: %w", device, err)
	}
	return ok, nil
}

// deviceErrorsWhere строит WHERE-условие и аргументы для device_errors.
// Все значения передаются как параметры ($n) — защита от SQL-инъекций; строки
// фильтров никогда не подставляются в SQL.
func deviceErrorsWhere(from, to time.Time, kind, device string) (string, []any) {
	q := " WHERE ts >= $1 AND ts <= $2"
	args := []any{from.UTC(), to.UTC()}
	if kind != "" {
		args = append(args, kind)
		q += fmt.Sprintf(" AND kind = $%d", len(args))
	}
	if device != "" {
		args = append(args, device)
		q += fmt.Sprintf(" AND (device = $%d OR name = $%d)", len(args), len(args))
	}
	return q, args
}

// DeviceErrors возвращает историю ошибок за период [from,to] с необязательными
// фильтрами по типу (kind) и устройству (device, точное совпадение), по УБЫВАНИЮ ts
// (последние сверху) с пагинацией limit/offset. Все фильтры — параметризованные ($n).
func (s *pgStore) DeviceErrors(from, to time.Time, kind, device string, limit, offset int) ([]DeviceErrorRow, error) {
	where, args := deviceErrorsWhere(from, to, kind, device)
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	args = append(args, limit, offset)
	q := fmt.Sprintf(`SELECT device, name, kind, code, msg, ts FROM sunreceiver.device_errors%s ORDER BY ts DESC LIMIT $%d OFFSET $%d`,
		where, len(args)-1, len(args))
	rows, err := s.pool.Query(s.ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("pg query device errors: %w", err)
	}
	defer rows.Close()
	var out []DeviceErrorRow
	for rows.Next() {
		var r DeviceErrorRow
		if err := rows.Scan(&r.Device, &r.Name, &r.Kind, &r.Code, &r.Msg, &r.TS); err != nil {
			return nil, fmt.Errorf("pg scan device error: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pg rows device errors: %w", err)
	}
	return out, nil
}

// DeviceErrorsCount возвращает общее число записей истории ошибок по тем же фильтрам
// (для пагинации). Параметризованный запрос.
func (s *pgStore) DeviceErrorsCount(from, to time.Time, kind, device string) (int, error) {
	where, args := deviceErrorsWhere(from, to, kind, device)
	var n int
	if err := s.pool.QueryRow(s.ctx, "SELECT count(*) FROM sunreceiver.device_errors"+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("pg count device errors: %w", err)
	}
	return n, nil
}

// Bms26Averages возвращает 5-минутные усреднённые точки одной BMS (name = serial)
// за период [start, end] включительно, по возрастанию ts.
func (s *pgStore) Bms26Averages(name string, start, end time.Time) ([]bms26Snapshot, error) {
	return s.selectBms26Range(name, start, end)
}

// Bms26AveragesAll возвращает 5-минутные усреднённые точки BMS ВСЕХ устройств
// (malina26) за период [start, end] — для восстановления Redis-ряда.
func (s *pgStore) Bms26AveragesAll(start, end time.Time) ([]bms26Snapshot, error) {
	return s.selectBms26Range("", start, end)
}

// Dts017AveragesAll возвращает 5-минутные усреднённые точки DTS017M за период
// [start, end] включительно, по возрастанию ts. Используется для реставрации
// Redis-ряда sunreceiver:dts017m:series из PG при пустом Redis
// (см. restoreRedisFromPG).
func (s *pgStore) Dts017AveragesAll(start, end time.Time) ([]dts017Snapshot, error) {
	snaps, err := s.selectAvgRows(avgSpecByTable("sunreceiver.dts017m_averages_r"), "", start, end)
	if err != nil {
		return nil, err
	}
	out := make([]dts017Snapshot, 0, len(snaps))
	for _, sn := range snaps {
		out = append(out, dts017Snapshot{Name: sn.Name, Timestamp: sn.Timestamp, Values: vcToFloatMap(sn.Values)})
	}
	return out, nil
}

// AGMPZEMAveragesAll/AGMBK300AveragesAll возвращают 5-минутные точки источника.
func (s *pgStore) agmAveragesAll(table string, start, end time.Time) ([]agmSnapshot, error) {
	snaps, err := s.selectAvgRows(avgSpecByTable(table), "", start, end)
	if err != nil {
		return nil, err
	}
	out := make([]agmSnapshot, 0, len(snaps))
	for _, sn := range snaps {
		out = append(out, agmSnapshot{Name: sn.Name, Timestamp: sn.Timestamp, Values: vcToFloatMap(sn.Values)})
	}
	return out, nil
}

func (s *pgStore) AGMPZEMAveragesAll(start, end time.Time) ([]agmSnapshot, error) {
	return s.agmAveragesAll(agmPZEMAvgTable, start, end)
}
func (s *pgStore) AGMBK300AveragesAll(start, end time.Time) ([]agmSnapshot, error) {
	return s.agmAveragesAll(agmBKAvgTable, start, end)
}

// DailyTariffsRange возвращает финализированные посуточные тарифы счётчика
// (день/ночь × потребление/отдача, kWh) за период [start, end), отсортированные по
// дню возрастанию. Дни без финализации (finalized IS NULL) пропускаются. start/end
// должны передаваться в локальной зоне (границы суток).
func (s *pgStore) DailyTariffsRange(start, end time.Time) ([]meterDayStat, error) {
	rows, err := s.pool.Query(s.ctx, `
SELECT day, import_day, import_night, export_day, export_night
FROM sunreceiver.dds238_daily_tariffs
WHERE finalized IS NOT NULL
  AND import_day IS NOT NULL AND import_night IS NOT NULL
  AND export_day IS NOT NULL AND export_night IS NOT NULL
  AND day >= $1 AND day < $2
ORDER BY day ASC`, start, end)
	if err != nil {
		return nil, fmt.Errorf("pg daily_tariffs range: %w", err)
	}
	defer rows.Close()

	got := []meterDayStat{}
	for rows.Next() {
		var day time.Time
		var st meterDayStat
		if err := rows.Scan(&day, &st.ImportDay, &st.ImportNight, &st.ExportDay, &st.ExportNight); err != nil {
			return nil, fmt.Errorf("pg daily_tariffs range scan: %w", err)
		}
		st.Day = day.Format("2006-01-02")
		got = append(got, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pg daily_tariffs range rows: %w", err)
	}
	return got, nil
}

// meterBoundaryRow — фиксированные граничные показания Import/Export (kWh) одного
// календарного дня из daily_tariffs. Поля могут быть nil, если граница ещё не
// захвачена (показание NULL в БД).
type meterBoundaryRow struct {
	Import0000 *float64 // на 00:00 дня
	Import0700 *float64 // на 07:00 дня
	Import2300 *float64 // на 23:00 дня
	ImportNext *float64 // на 00:00 следующего дня (закрытие ночного тарифа дня)
	Export0000 *float64
	Export0700 *float64
	Export2300 *float64
	ExportNext *float64
}

// MeterBoundaryValues возвращает фиксированные граничные показания счётчика за
// календарный день day (локальная зона). Используется дашбордом для расчёта
// незавершённых тарифных величин текущих суток: день ещё не финализирован, но
// уже есть захваченные на 00:00/07:00/23:00 показания. day передаётся в локальной
// зоне (начало суток).
func (s *pgStore) MeterBoundaryValues(day time.Time) (*meterBoundaryRow, error) {
	var row meterBoundaryRow
	err := s.pool.QueryRow(s.ctx, `
SELECT import_0000, import_0700, import_2300, import_next,
       export_0000, export_0700, export_2300, export_next
FROM sunreceiver.dds238_daily_tariffs
WHERE day = $1`, day).Scan(
		&row.Import0000, &row.Import0700, &row.Import2300, &row.ImportNext,
		&row.Export0000, &row.Export0700, &row.Export2300, &row.ExportNext)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &meterBoundaryRow{}, nil
		}
		return nil, fmt.Errorf("pg meter boundary values: %w", err)
	}
	return &row, nil
}

// parseTS разбирает timestamp снимка (RFC3339) в time.Time. При ошибке
// парсинга — ok=false (вызывающий должен пропустить снимок).
func parseTS(s string) (time.Time, bool) {
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// Close закрывает пул соединений.
func (s *pgStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}
