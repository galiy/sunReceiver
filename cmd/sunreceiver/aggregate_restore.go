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
	"fmt"
	"log"
	"sort"
	"time"
)

// Восстановление отсутствующих 5-минутных агрегатов PG из сырья Redis.
//
// RedisTimeSeries хранит сырьё до tsRetentionMs (60 суток); в PG пишутся только
// 5-минутные средние. Если PostgreSQL был недоступен (на старте или в рантайме),
// за пропущенные 5-минутные бакеты точек в PG нет. При старте и после
// восстановления связи с PG сканируем окно хранения Redis, находим для каждого
// ключа отсутствующие в PG бакета и добираем их из Redis серверной агрегацией
// avg/last (без выгрузки сырья). Существующие строки PG не перезаписываются
// (ON CONFLICT DO NOTHING).

const (
	// aggregateRestoreChunk — максимальная длина одного запроса к RedisTimeSeries
	// при доборе (ограничивает объём ответа/память; бакеты выровнены по 5 мин).
	aggregateRestoreChunk = 7 * 24 * time.Hour
	// aggregateRestoreMetaTimeout — таймаут чтения существующих ключей/точек PG.
	aggregateRestoreMetaTimeout = 30 * time.Second
)

type restoreInterval struct {
	start time.Time
	end   time.Time
}

// missingBucketRanges возвращает непрерывные интервалы 5-минутных бакетов
// [start,end), отсутствующих в existing (ключ — UnixMilli начала бакета).
func missingBucketRanges(existing map[int64]bool, start, end time.Time, step time.Duration) []restoreInterval {
	var out []restoreInterval
	var cur time.Time
	for t := start; t.Before(end); t = t.Add(step) {
		if existing[t.UnixMilli()] {
			if !cur.IsZero() {
				out = append(out, restoreInterval{cur, t})
				cur = time.Time{}
			}
			continue
		}
		if cur.IsZero() {
			cur = t
		}
	}
	if !cur.IsZero() {
		out = append(out, restoreInterval{cur, end})
	}
	return out
}

// chunkRestoreIntervals режет длинные интервалы на куски не длиннее maxDur.
func chunkRestoreIntervals(in []restoreInterval, maxDur time.Duration) []restoreInterval {
	out := make([]restoreInterval, 0, len(in))
	for _, r := range in {
		for r.start.Before(r.end) {
			e := r.start.Add(maxDur)
			if e.After(r.end) {
				e = r.end
			}
			out = append(out, restoreInterval{r.start, e})
			r.start = e
		}
	}
	return out
}

func restoreWindow(now time.Time) (time.Time, time.Time) {
	end := floorToStep(now)
	// Первый бакет на самой границе retention может быть уже частично удалён
	// RedisTimeSeries — начинаем со следующего полного 5-минутного бакета.
	start := floorToStep(now.Add(-time.Duration(tsRetentionMs) * time.Millisecond)).Add(avgStep)
	return start, end
}

// tsKindLabels возвращает метки всех серий RedisTimeSeries указанного kind
// (TS.MGET WITHLABELS — по одной последней точке на серию, без выгрузки истории).
// Используется, чтобы найти устройства, которых уже нет в current/PG, но сырьё
// которых ещё хранится в Redis.
func (s *redisStore) tsKindLabels(kind string) ([]map[string]string, error) {
	res, err := s.rdb.Do(s.ctx, "TS.MGET", "WITHLABELS", "FILTER", "kind="+kind).Result()
	if err != nil {
		return nil, fmt.Errorf("TS.MGET kind=%s: %w", kind, err)
	}
	items, ok := res.([]any)
	if !ok {
		return nil, nil
	}
	out := make([]map[string]string, 0, len(items))
	for _, it := range items {
		row, ok := it.([]any)
		if !ok || len(row) < 2 {
			continue
		}
		lbl := map[string]string{}
		switch raw := row[1].(type) {
		case []any:
			for i := 0; i < len(raw); i++ {
				if pair, ok := raw[i].([]any); ok && len(pair) >= 2 {
					lbl[tsString(pair[0])] = tsString(pair[1])
				} else if i+1 < len(raw) {
					lbl[tsString(raw[i])] = tsString(raw[i+1])
					i++
				}
			}
		}
		if len(lbl) > 0 {
			out = append(out, lbl)
		}
	}
	return out, nil
}

// existingAvgBucketTimes загружает из PG существующие (ключ, ts) таблицы *_r за
// [start, end). Используется, чтобы добирать только отсутствующие бакеты.
func (s *pgStore) existingAvgBucketTimes(table string, start, end time.Time) (map[string]map[int64]bool, error) {
	sp := avgSpecByTable(table)
	if sp == nil {
		return nil, fmt.Errorf("неизвестная таблица агрегатов %q", table)
	}
	ctx, cancel := context.WithTimeout(s.ctx, aggregateRestoreMetaTimeout)
	defer cancel()
	q := fmt.Sprintf("SELECT %s, ts FROM %s WHERE ts >= $1 AND ts < $2", sp.key, table)
	rows, err := s.pool.Query(ctx, q, start.UTC(), end.UTC())
	if err != nil {
		return nil, fmt.Errorf("pg existing %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]map[int64]bool{}
	for rows.Next() {
		var (
			key string
			ts  time.Time
		)
		if err := rows.Scan(&key, &ts); err != nil {
			return nil, fmt.Errorf("pg scan existing %s: %w", table, err)
		}
		m := out[key]
		if m == nil {
			m = map[int64]bool{}
			out[key] = m
		}
		m[ts.UTC().UnixMilli()] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pg existing %s: %w", table, err)
	}
	return out, nil
}

// ensureExistingKeyMap гарантирует непустую карту существующих бакетов для ключа.
func ensureExistingKeyMap(existing map[string]map[int64]bool, key string) map[int64]bool {
	m := existing[key]
	if m == nil {
		m = map[int64]bool{}
		existing[key] = m
	}
	return m
}

// mergeBackfillSeries заменяет для тегов useLast значения серии avg на серию last
// (накопительные/последние величины). Ключ серии совпадает (kind/device/tag).
func mergeBackfillSeries(avgSeries, lastSeries []tsSeries, useLast func(tag string) bool) []tsSeries {
	lastByKey := make(map[string]tsSeries, len(lastSeries))
	for _, ser := range lastSeries {
		lastByKey[ser.Key] = ser
	}
	out := make([]tsSeries, 0, len(avgSeries))
	for _, ser := range avgSeries {
		tag := tsLabelUnescape(ser.Labels["tag"])
		if useLast(tag) {
			if ls, ok := lastByKey[ser.Key]; ok {
				out = append(out, ls)
				continue
			}
		}
		out = append(out, ser)
	}
	return out
}

// queryDeviceKindBackfill читает 5-минутные значения одного kind (и, если задан,
// одного device) из RedisTimeSeries серверной агрегацией avg/last и собирает
// снимки устройств (по одному на устройство×бакет).
func queryDeviceKindBackfill(store *redisStore, kind, device string, start, end time.Time) ([]deviceSnapshot, error) {
	if !start.Before(end) {
		return nil, nil
	}
	bucket := int64(avgStep / time.Millisecond)
	filters := []string{"kind=" + kind}
	if device != "" {
		filters = append(filters, "device="+device)
	}
	avgSeries, err := store.tsMRangeAgg(start, end, "avg", bucket, filters...)
	if err != nil {
		return nil, err
	}
	lastSeries, err := store.tsMRangeAgg(start, end, "last", bucket, filters...)
	if err != nil {
		return nil, err
	}
	merged := mergeBackfillSeries(avgSeries, lastSeries, func(tag string) bool { return accumulatorTags[tag] })
	snaps := tsGroupSnapshots(merged)
	for i := range snaps {
		switch kind {
		case "dds238":
			snaps[i].IP = meterDeviceKey
		case "map":
			snaps[i].IP = mapDevKey
		case "kes":
			snaps[i].IP = kesKeyByName(snaps[i].Name)
		}
	}
	return snaps, nil
}

type restoreAvgRow struct {
	sp   *avgSpec
	key  string
	ts   time.Time
	meta map[string]string
	vc   valuesContract
}

// insertRestoreAvgRows пишет восстановленные строки пачками ON CONFLICT DO NOTHING
// (не перезаписывают существующие точные данные PG); возвращает число реально
// вставленных строк.
func insertRestoreAvgRows(pg *pgStore, rows []restoreAvgRow, ctx context.Context) (int, error) {
	const chunk = 100
	total := 0
	for i := 0; i < len(rows); i += chunk {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		j := i + chunk
		if j > len(rows) {
			j = len(rows)
		}
		part := rows[i:j]
		var inserted int64
		err := retryPgCtx(ctx, func() error {
			inserted = 0
			return pg.withTx(func(q pgExecer) error {
				for _, r := range part {
					n, err := insertAvgRowNoClobberCount(q, pg.ctx, r.sp, r.key, r.ts, r.meta, r.vc)
					if err != nil {
						return err
					}
					inserted += n
				}
				return nil
			})
		}, 3)
		if err != nil {
			return total, err
		}
		total += int(inserted)
	}
	return total, nil
}

// restoreGenericKind добирает пропущенные агрегаты одного kind общих устройств
// (инверторы deye/sofar, DDS238, МАП, КЭС). keys — дополнительные ключи из
// текущих снимков/серий Redis (чтобы восстановить таблицу, даже если в PG строк
// ещё нет).
func restoreGenericKind(store *redisStore, pg *pgStore, kind, table, deviceLabel string, keys []string, start, end time.Time, ctx context.Context) (int, error) {
	existing, err := pg.existingAvgBucketTimes(table, start, end)
	if err != nil {
		return 0, err
	}
	keySet := map[string]bool{}
	for k := range existing {
		keySet[k] = true
	}
	for _, k := range keys {
		if k != "" {
			keySet[k] = true
		}
	}
	ordered := make([]string, 0, len(keySet))
	for k := range keySet {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)

	total := 0
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	for _, key := range ordered {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		ranges := missingBucketRanges(existing[key], start, end, avgStep)
		if len(ranges) == 0 {
			continue
		}
		devFilter := deviceLabel
		switch kind {
		case "deye", "sofar":
			devFilter = key
		case "kes":
			devFilter = kesKeyByName(key)
		}
		for _, ch := range chunkRestoreIntervals(ranges, aggregateRestoreChunk) {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			snaps, err := queryDeviceKindBackfill(store, kind, devFilter, ch.start, ch.end)
			if err != nil {
				log.Printf("aggregate restore (%s): чтение Redis: %v", kind, err)
				noteErr(err)
				continue
			}
			rows := make([]restoreAvgRow, 0, len(snaps))
			for _, sn := range snaps {
				ts, perr := time.Parse(time.RFC3339, sn.Timestamp)
				if perr != nil {
					continue
				}
				ts = floorToStep(ts)
				if ts.Before(ch.start) || !ts.Before(ch.end) {
					continue
				}
				var (
					sp   *avgSpec
					rkey string
					meta map[string]string
				)
				switch {
				case invBrandByKind(sn.Kind) != nil:
					b := invBrandByKind(sn.Kind)
					sp = b.spec()
					rkey = snapKey(sn)
					meta = map[string]string{"name": sn.Name, "device_sn": sn.DeviceSN, "ip": sn.IP, "placement": sn.Placement}
				case sn.IP == meterDeviceKey:
					sp = avgSpecByTable("sunreceiver.dds238_averages_r")
					rkey = sn.Name
					meta = map[string]string{"device_sn": sn.DeviceSN}
				case sn.IP == mapDevKey:
					sp = avgSpecByTable("sunreceiver.map_averages_r")
					rkey = sn.Name
					meta = map[string]string{"device_sn": sn.DeviceSN}
				case isKesKey(sn.IP):
					sp = avgSpecByTable("sunreceiver.kes_averages_r")
					rkey = sn.Name
					meta = map[string]string{"device_sn": sn.DeviceSN}
				}
				if sp == nil || rkey == "" {
					continue
				}
				em := ensureExistingKeyMap(existing, rkey)
				if em[ts.UnixMilli()] {
					continue
				}
				vc := averageValues([]deviceSnapshot{sn})
				if len(vc) == 0 {
					continue
				}
				em[ts.UnixMilli()] = true
				rows = append(rows, restoreAvgRow{sp: sp, key: rkey, ts: ts, meta: meta, vc: vc})
			}
			n, err := insertRestoreAvgRows(pg, rows, ctx)
			total += n
			if err != nil {
				log.Printf("aggregate restore (%s): запись PG: %v", kind, err)
				noteErr(err)
				continue
			}
		}
	}
	return total, firstErr
}

func restoreGenericAggregates(store *redisStore, pg *pgStore, start, end time.Time, ctx context.Context) (int, error) {
	total := 0
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	add := func(n int, err error, name string) {
		total += n
		if err != nil {
			log.Printf("aggregate restore (%s): %v", name, err)
			noteErr(err)
		}
	}
	seriesKeys := func(kind string) ([]string, error) {
		labels, err := store.tsKindLabels(kind)
		if err != nil {
			log.Printf("aggregate restore (%s): список устройств из Redis: %v", kind, err)
			return nil, err
		}
		out := make([]string, 0, len(labels))
		for _, l := range labels {
			var v string
			switch kind {
			case "deye", "sofar":
				v = tsLabelUnescape(l["device"])
			default:
				v = tsLabelUnescape(l["name"])
			}
			if v != "" {
				out = append(out, v)
			}
		}
		return out, nil
	}

	// Ключи текущих снимков и серий Redis (дополняют ключи из PG).
	var deyeKeys, sofarKeys []string
	if ks, err := store.rdb.HKeys(store.ctx, deyeBrand.curKey).Result(); err != nil {
		log.Printf("aggregate restore (deye): ключи current: %v", err)
		noteErr(err)
	} else {
		deyeKeys = ks
	}
	if ks, err := store.rdb.HKeys(store.ctx, sofarBrand.curKey).Result(); err != nil {
		log.Printf("aggregate restore (sofar): ключи current: %v", err)
		noteErr(err)
	} else {
		sofarKeys = ks
	}
	if ks, err := seriesKeys("deye"); err != nil {
		noteErr(err)
	} else {
		deyeKeys = append(deyeKeys, ks...)
	}
	if ks, err := seriesKeys("sofar"); err != nil {
		noteErr(err)
	} else {
		sofarKeys = append(sofarKeys, ks...)
	}

	var ddsKeys, mapKeys, kesKeys []string
	if sn, err := store.Dds238Current(); err != nil {
		log.Printf("aggregate restore (dds238): current: %v", err)
		noteErr(err)
	} else if sn != nil {
		ddsKeys = append(ddsKeys, sn.Name)
	}
	if sn, err := store.MapCurrent(); err != nil {
		log.Printf("aggregate restore (map): current: %v", err)
		noteErr(err)
	} else if sn != nil {
		mapKeys = append(mapKeys, sn.Name)
	}
	if ks, err := store.KesCurrent(); err != nil {
		log.Printf("aggregate restore (kes): current: %v", err)
		noteErr(err)
	} else {
		for _, sn := range ks {
			kesKeys = append(kesKeys, sn.Name)
		}
	}
	if ks, err := seriesKeys("dds238"); err != nil {
		noteErr(err)
	} else {
		ddsKeys = append(ddsKeys, ks...)
	}
	if ks, err := seriesKeys("map"); err != nil {
		noteErr(err)
	} else {
		mapKeys = append(mapKeys, ks...)
	}
	if ks, err := seriesKeys("kes"); err != nil {
		noteErr(err)
	} else {
		kesKeys = append(kesKeys, ks...)
	}

	n, err := restoreGenericKind(store, pg, "deye", "sunreceiver.deye_averages_r", "", deyeKeys, start, end, ctx)
	add(n, err, "deye")
	n, err = restoreGenericKind(store, pg, "sofar", "sunreceiver.sofar_averages_r", "", sofarKeys, start, end, ctx)
	add(n, err, "sofar")
	n, err = restoreGenericKind(store, pg, "dds238", "sunreceiver.dds238_averages_r", meterDeviceKey, ddsKeys, start, end, ctx)
	add(n, err, "dds238")
	n, err = restoreGenericKind(store, pg, "map", "sunreceiver.map_averages_r", mapDevKey, mapKeys, start, end, ctx)
	add(n, err, "map")
	n, err = restoreGenericKind(store, pg, "kes", "sunreceiver.kes_averages_r", "", kesKeys, start, end, ctx)
	add(n, err, "kes")
	return total, firstErr
}

// restoreDts017Aggregates добирает пропущенные агрегаты DTS017M из Redis.
// PG-ключ всегда стабильный dts017DeviceKey (как у живого аккумулятора), а не
// отображаемое имя счётчика из меток RedisTimeSeries.
func restoreDts017Aggregates(store *redisStore, pg *pgStore, start, end time.Time, ctx context.Context) (int, error) {
	table := "sunreceiver.dts017m_averages_r"
	sp := avgSpecByTable(table)
	if sp == nil {
		return 0, fmt.Errorf("нет spec для %s", table)
	}
	existing, err := pg.existingAvgBucketTimes(table, start, end)
	if err != nil {
		return 0, err
	}
	key := dts017DeviceKey
	ranges := missingBucketRanges(existing[key], start, end, avgStep)
	if len(ranges) == 0 {
		return 0, nil
	}
	total := 0
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	for _, ch := range chunkRestoreIntervals(ranges, aggregateRestoreChunk) {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		snaps, err := store.QueryDts017SeriesBackfill(ch.start, ch.end)
		if err != nil {
			log.Printf("aggregate restore (dts017m): чтение Redis: %v", err)
			noteErr(err)
			continue
		}
		rows := make([]restoreAvgRow, 0, len(snaps))
		for _, sn := range snaps {
			ts, perr := time.Parse(time.RFC3339, sn.Timestamp)
			if perr != nil {
				continue
			}
			ts = floorToStep(ts)
			if ts.Before(ch.start) || !ts.Before(ch.end) {
				continue
			}
			em := ensureExistingKeyMap(existing, key)
			if em[ts.UnixMilli()] {
				continue
			}
			vcMap := averageDts017([]dts017Snapshot{sn})
			if len(vcMap) == 0 {
				continue
			}
			vc := make(valuesContract, len(vcMap))
			for k, v := range vcMap {
				vc[k] = v
			}
			em[ts.UnixMilli()] = true
			rows = append(rows, restoreAvgRow{sp: sp, key: key, ts: ts, vc: vc})
		}
		n, err := insertRestoreAvgRows(pg, rows, ctx)
		total += n
		if err != nil {
			log.Printf("aggregate restore (dts017m): запись PG: %v", err)
			noteErr(err)
			continue
		}
	}
	return total, firstErr
}

// queryAGMBackfill читает 5-минутные агрегаты одного источника AGM из RT:
// avg — обычные теги, last — накопительные/статусные, max — флаги аварий
// (далее порог >0.5 → 1 в averageAGM).
func queryAGMBackfill(store *redisStore, source string, start, end time.Time) ([]agmSnapshot, error) {
	device := agmPZEMDeviceKey
	if source != "pzem" {
		device = agmBKDeviceKey
	}
	bucket := int64(avgStep / time.Millisecond)
	filters := []string{"kind=agm", "device=" + device}
	avgSeries, err := store.tsMRangeAgg(start, end, "avg", bucket, filters...)
	if err != nil {
		return nil, err
	}
	lastSeries, err := store.tsMRangeAgg(start, end, "last", bucket, filters...)
	if err != nil {
		return nil, err
	}
	maxSeries, err := store.tsMRangeAgg(start, end, "max", bucket, filters...)
	if err != nil {
		return nil, err
	}
	lastByKey := make(map[string]tsSeries, len(lastSeries))
	for _, ser := range lastSeries {
		lastByKey[ser.Key] = ser
	}
	maxByKey := make(map[string]tsSeries, len(maxSeries))
	for _, ser := range maxSeries {
		maxByKey[ser.Key] = ser
	}
	merged := make([]tsSeries, 0, len(avgSeries))
	for _, ser := range avgSeries {
		tag := tsLabelUnescape(ser.Labels["tag"])
		switch {
		case agmCumulativeTags[tag] || agmLastValueTags[tag]:
			if ls, ok := lastByKey[ser.Key]; ok {
				merged = append(merged, ls)
				continue
			}
		case agmAlarmTags[tag]:
			if ms, ok := maxByKey[ser.Key]; ok {
				merged = append(merged, ms)
				continue
			}
		}
		merged = append(merged, ser)
	}
	snaps := assembleAGMSeries(merged)
	out := make([]agmSnapshot, 0, len(snaps))
	for _, sn := range snaps {
		vc := averageAGM([]agmSnapshot{sn})
		if len(vc) == 0 {
			continue
		}
		sn.Values = vc
		out = append(out, sn)
	}
	return out, nil
}

// restoreAGMAggregates добирает пропущенные агрегаты AGM (PZEM/BK300).
func restoreAGMAggregates(store *redisStore, pg *pgStore, start, end time.Time, ctx context.Context) (int, error) {
	total := 0
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	for _, src := range []struct {
		source string
		table  string
		key    string
	}{
		{"pzem", agmPZEMAvgTable, agmPZEMDeviceKey},
		{"bk300", agmBKAvgTable, agmBKDeviceKey},
	} {
		sp := avgSpecByTable(src.table)
		if sp == nil {
			continue
		}
		existing, err := pg.existingAvgBucketTimes(src.table, start, end)
		if err != nil {
			log.Printf("aggregate restore (%s): %v", src.source, err)
			noteErr(err)
			continue
		}
		// AGM-источники имеют фиксированные ключи agm-pzem/agm-bk300.
		key := src.key
		for _, ch := range chunkRestoreIntervals(missingBucketRanges(existing[key], start, end, avgStep), aggregateRestoreChunk) {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			snaps, err := queryAGMBackfill(store, src.source, ch.start, ch.end)
			if err != nil {
				log.Printf("aggregate restore (%s): чтение Redis: %v", src.source, err)
				noteErr(err)
				continue
			}
			rows := make([]restoreAvgRow, 0, len(snaps))
			for _, sn := range snaps {
				ts, perr := time.Parse(time.RFC3339Nano, sn.Timestamp)
				if perr != nil {
					continue
				}
				ts = floorToStep(ts)
				if ts.Before(ch.start) || !ts.Before(ch.end) {
					continue
				}
				em := ensureExistingKeyMap(existing, key)
				if em[ts.UnixMilli()] {
					continue
				}
				vc := make(valuesContract, len(sn.Values))
				for k, v := range sn.Values {
					vc[k] = v
				}
				if len(vc) == 0 {
					continue
				}
				em[ts.UnixMilli()] = true
				rows = append(rows, restoreAvgRow{sp: sp, key: key, ts: ts, vc: vc})
			}
			n, err := insertRestoreAvgRows(pg, rows, ctx)
			total += n
			if err != nil {
				log.Printf("aggregate restore (%s): запись PG: %v", src.source, err)
				noteErr(err)
				continue
			}
		}
	}
	return total, firstErr
}

type bms26RestoreMeta struct {
	base    string
	bmsType string
}

// bms26LatestMeta возвращает последние непустые base/bms_type из PG отдельно по
// каждому полю (без нижней границы по времени: метаданные могут быть старше окна
// добора; пустые строки не затирают валидные). При ошибке одного из полей
// возвращает частично заполненную карту и ошибку.
func (s *pgStore) bms26LatestMeta() (map[string]bms26RestoreMeta, error) {
	out := map[string]bms26RestoreMeta{}
	var firstErr error
	load := func(col string, set func(*bms26RestoreMeta, string)) {
		ctx, cancel := context.WithTimeout(s.ctx, aggregateRestoreMetaTimeout)
		defer cancel()
		q := fmt.Sprintf(`SELECT DISTINCT ON (name) name, %s
FROM sunreceiver.bms26_averages_r
WHERE %s <> ''
ORDER BY name, ts DESC`, col, col)
		rows, err := s.pool.Query(ctx, q)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return
		}
		defer rows.Close()
		for rows.Next() {
			var name, val string
			if err := rows.Scan(&name, &val); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			m := out[name]
			set(&m, val)
			out[name] = m
		}
		if err := rows.Err(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	load("base", func(m *bms26RestoreMeta, v string) { m.base = v })
	load("bms_type", func(m *bms26RestoreMeta, v string) { m.bmsType = v })
	return out, firstErr
}

// insertBms26RestoreNoClobber пишет восстановленные точки BMS26 пачками, только
// отсутствующие (ON CONFLICT DO NOTHING для родителя и дочерних таблиц);
// возвращает число реально вставленных родительских строк.
func insertBms26RestoreNoClobber(pg *pgStore, pts []bms26Snapshot, ctx context.Context) (int, error) {
	const chunk = 50
	total := 0
	for i := 0; i < len(pts); i += chunk {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		j := i + chunk
		if j > len(pts) {
			j = len(pts)
		}
		part := pts[i:j]
		var inserted int64
		err := retryPgCtx(ctx, func() error {
			inserted = 0
			return pg.withTx(func(q pgExecer) error {
				for _, sn := range part {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					ts, perr := time.Parse(time.RFC3339, sn.Timestamp)
					if perr != nil {
						continue
					}
					n, err := insertBms26AveragedExecNoClobberCount(q, pg.ctx, sn.Serial, ts, sn)
					if err != nil {
						return err
					}
					inserted += n
				}
				return nil
			})
		}, 3)
		if err != nil {
			return total, err
		}
		total += int(inserted)
	}
	return total, nil
}

// fillBms26Meta подставляет пустые Base/BmsType из current и PG независимо по
// каждому полю (непустое значение current имеет приоритет).
func fillBms26Meta(sn *bms26Snapshot, cur, pg map[string]bms26RestoreMeta) {
	if sn.Base == "" {
		if m, ok := cur[sn.Serial]; ok && m.base != "" {
			sn.Base = m.base
		} else if m, ok := pg[sn.Serial]; ok {
			sn.Base = m.base
		}
	}
	if sn.BmsType == "" {
		if m, ok := cur[sn.Serial]; ok && m.bmsType != "" {
			sn.BmsType = m.bmsType
		} else if m, ok := pg[sn.Serial]; ok {
			sn.BmsType = m.bmsType
		}
	}
}

// restoreBms26Aggregates добирает пропущенные агрегаты BMS26 из Redis.
func restoreBms26Aggregates(store *redisStore, pg *pgStore, start, end time.Time, ctx context.Context) (int, error) {
	existing, err := pg.existingAvgBucketTimes(bms26AvgTable, start, end)
	if err != nil {
		return 0, err
	}
	curMeta := map[string]bms26RestoreMeta{}
	cur, err := store.Bms26Current()
	if err != nil {
		log.Printf("aggregate restore (bms26): current: %v", err)
		return 0, err
	}
	for _, sn := range cur {
		curMeta[sn.Serial] = bms26RestoreMeta{base: sn.Base, bmsType: sn.BmsType}
	}
	pgMeta, err := pg.bms26LatestMeta()
	if err != nil {
		log.Printf("aggregate restore (bms26): метаданные PG: %v", err)
		return 0, err
	}
	keySet := map[string]bool{}
	for k := range existing {
		keySet[k] = true
	}
	for k := range curMeta {
		keySet[k] = true
	}
	for k := range pgMeta {
		keySet[k] = true
	}
	// Сериалы, которые есть только в RedisTimeSeries (устройство уже выпало из
	// current/pruned, а PG за период его работы не писал).
	labels, err := store.tsKindLabels("bms26")
	if err != nil {
		log.Printf("aggregate restore (bms26): список сериалов из Redis: %v", err)
		return 0, err
	}
	for _, l := range labels {
		if d := tsLabelUnescape(l["device"]); d != "" {
			keySet[d] = true
		}
	}
	ordered := make([]string, 0, len(keySet))
	for k := range keySet {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)

	total := 0
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	for _, serial := range ordered {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		ranges := missingBucketRanges(existing[serial], start, end, avgStep)
		if len(ranges) == 0 {
			continue
		}
		for _, ch := range chunkRestoreIntervals(ranges, aggregateRestoreChunk) {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			snaps, err := store.QueryBms26SeriesBackfillFor(serial, ch.start, ch.end)
			if err != nil {
				log.Printf("aggregate restore (bms26 %s): чтение Redis: %v", serial, err)
				noteErr(err)
				continue
			}
			pts := make([]bms26Snapshot, 0, len(snaps))
			for _, sn := range snaps {
				if sn.Serial != serial {
					continue
				}
				ts, perr := time.Parse(time.RFC3339, sn.Timestamp)
				if perr != nil {
					continue
				}
				ts = floorToStep(ts)
				if ts.Before(ch.start) || !ts.Before(ch.end) {
					continue
				}
				em := ensureExistingKeyMap(existing, serial)
				if em[ts.UnixMilli()] {
					continue
				}
				fillBms26Meta(&sn, curMeta, pgMeta)
				sn.Timestamp = ts.Format(time.RFC3339)
				em[ts.UnixMilli()] = true
				pts = append(pts, sn)
			}
			n, err := insertBms26RestoreNoClobber(pg, pts, ctx)
			total += n
			if err != nil {
				log.Printf("aggregate restore (bms26 %s): запись PG: %v", serial, err)
				noteErr(err)
				continue
			}
		}
	}
	return total, firstErr
}

// restoreMissingAggregates — один проход добра отсутствующих 5-минутных агрегатов
// PG из RedisTimeSeries за окно хранения Redis (tsRetentionMs). Возвращает число
// восстановленных строк и ошибку, если какой-либо этап/чанк завершился ошибкой
// (супервизор повторит проход).
func restoreMissingAggregates(store *redisStore, pg *pgStore, now time.Time, ctx context.Context) (int, error) {
	if store == nil || pg == nil {
		return 0, nil
	}
	start, end := restoreWindow(now)
	if !start.Before(end) {
		return 0, nil
	}
	total := 0
	var firstErr error
	add := func(name string, n int, err error) {
		total += n
		if err != nil {
			log.Printf("aggregate restore (%s): %v", name, err)
			if firstErr == nil {
				firstErr = err
			}
			return
		}
		if n > 0 {
			log.Printf("aggregate restore (%s): восстановлено %d 5-минутных точек", name, n)
		}
	}
	n, err := restoreGenericAggregates(store, pg, start, end, ctx)
	add("общие", n, err)
	n, err = restoreDts017Aggregates(store, pg, start, end, ctx)
	add("dts017m", n, err)
	n, err = restoreAGMAggregates(store, pg, start, end, ctx)
	add("agm", n, err)
	n, err = restoreBms26Aggregates(store, pg, start, end, ctx)
	add("bms26", n, err)
	return total, firstErr
}

// runAggregateRestoreSupervisor — фоновый супервизор PG-агрегатов:
//   - сразу после старта добирает пропущенные агрегаты из Redis;
//   - раз в 5 с проверяет связь с PG; после потери и восстановления связи
//     (перезапуск PostgreSQL) снова добирает пропуски за время недоступности;
//   - при ошибке живого бакета (retryPg поднимает pgWriteFailed) или ошибке
//     самого добора повторяет добор (с паузой 30 с при ошибках).
func runAggregateRestoreSupervisor(store *redisStore, pg *pgStore, ctx context.Context) {
	if pg == nil || store == nil {
		return
	}
	var nextRetry time.Time
	pendingErr := false
	restore := func(reason string) {
		pgWriteFailed.Store(false)
		t0 := time.Now()
		n, err := restoreMissingAggregates(store, pg, t0, ctx)
		if err != nil {
			pendingErr = true
			nextRetry = time.Now().Add(30 * time.Second)
			log.Printf("aggregate restore (%s): завершено с ошибками, восстановлено точек: %d, %.1f с", reason, n, time.Since(t0).Seconds())
			return
		}
		pendingErr = false
		nextRetry = time.Time{}
		log.Printf("aggregate restore (%s): завершено, восстановлено точек: %d, %.1f с", reason, n, time.Since(t0).Seconds())
	}
	restore("старт")

	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	wasUp := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := pg.pool.Ping(pingCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if wasUp {
				log.Printf("pg: связь потеряна: %v", err)
				wasUp = false
				pendingErr = true
				nextRetry = time.Time{}
			}
			continue
		}
		if !wasUp {
			wasUp = true
			log.Printf("pg: связь восстановлена — добираю пропущенные агрегаты из Redis")
			restore("восстановление PG")
			continue
		}
		if pendingErr && !nextRetry.IsZero() && time.Now().Before(nextRetry) {
			continue
		}
		if pgWriteFailed.Swap(false) {
			restore("после ошибки записи PG")
			continue
		}
		if pendingErr {
			restore("повтор добора")
		}
	}
}
