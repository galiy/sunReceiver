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
	"testing"
	"time"
)

func TestMissingBucketRanges(t *testing.T) {
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	end := start.Add(20 * time.Minute)
	existing := map[int64]bool{
		start.Add(5 * time.Minute).UnixMilli(): true,
	}
	got := missingBucketRanges(existing, start, end, avgStep)
	if len(got) != 2 {
		t.Fatalf("ranges=%+v, want 2", got)
	}
	if !got[0].start.Equal(start) || !got[0].end.Equal(start.Add(5*time.Minute)) {
		t.Errorf("range[0]=%+v", got[0])
	}
	if !got[1].start.Equal(start.Add(10*time.Minute)) || !got[1].end.Equal(end) {
		t.Errorf("range[1]=%+v", got[1])
	}

	chunks := chunkRestoreIntervals(got, 10*time.Minute)
	if len(chunks) != 2 {
		t.Fatalf("chunks=%+v, want 2", chunks)
	}
	long := []restoreInterval{{start, start.Add(25 * time.Minute)}}
	chunks = chunkRestoreIntervals(long, 10*time.Minute)
	if len(chunks) != 3 {
		t.Fatalf("chunks long=%+v, want 3", chunks)
	}
	if !chunks[2].start.Equal(start.Add(20*time.Minute)) || !chunks[2].end.Equal(start.Add(25*time.Minute)) {
		t.Errorf("chunks[2]=%+v", chunks[2])
	}
}

func TestMergeBms26Backfill(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	ts := time.UnixMilli(base).Format(time.RFC3339)
	labels := func(device, name, tag string) map[string]string {
		return map[string]string{"device": device, "name": name, "tag": tag}
	}
	last := []tsSeries{
		{Labels: labels("S", "BMS-1", "mode"), Points: []tsPoint{{base, 2}}},
		{Labels: labels("S", "BMS-1", "cycles"), Points: []tsPoint{{base, 100}}},
		{Labels: labels("S", "BMS-1", "flags"), Points: []tsPoint{{base, 1}}},
		{Labels: labels("S", "BMS-1", "soc"), Points: []tsPoint{{base, 55}}},
		{Labels: labels("S", "BMS-1", "current_a"), Points: []tsPoint{{base, 9}}},
	}
	avg := []tsSeries{
		{Labels: labels("S", "BMS-1", "soc"), Points: []tsPoint{{base, 60}}},
		{Labels: labels("S", "BMS-1", "current_a"), Points: []tsPoint{{base, 5.5}}},
		{Labels: labels("S", "BMS-1", "cell_1"), Points: []tsPoint{{base, 3.3}}},
	}
	max := []tsSeries{
		{Labels: labels("S", "BMS-1", "flags"), Points: []tsPoint{{base, 7}}},
		{Labels: labels("S", "BMS-1", "balance_mask"), Points: []tsPoint{{base, 3}}},
		{Labels: labels("S", "BMS-1", "alarm_1"), Points: []tsPoint{{base, 1}}},
		{Labels: labels("S", "BMS-1", "soc"), Points: []tsPoint{{base, 99}}}, // не OR-тег: должен игнорироваться
	}
	got := mergeBms26Backfill(avg, last, max)
	if len(got) != 1 {
		t.Fatalf("snapshots=%d, want 1", len(got))
	}
	sn := got[0]
	if sn.Serial != "S" || sn.DeviceName != "BMS-1" || sn.Timestamp != ts {
		t.Errorf("meta=%+v", sn)
	}
	if sn.Mode != 2 || sn.Cycles != 100 || sn.Flags != 7 {
		t.Errorf("mode=%d cycles=%d flags=%d", sn.Mode, sn.Cycles, sn.Flags)
	}
	if !approx(sn.Soc, 60) || !approx(sn.CurrentA, 5.5) {
		t.Errorf("soc=%v current=%v", sn.Soc, sn.CurrentA)
	}
	if sn.BalanceMask != 3 || len(sn.AlarmBytes) == 0 || sn.AlarmBytes[0] != 1 {
		t.Errorf("balance=%d alarms=%v", sn.BalanceMask, sn.AlarmBytes)
	}
	if len(sn.CellsV) != 1 || !approx(sn.CellsV[0], 3.3) {
		t.Errorf("cells=%v", sn.CellsV)
	}
}

func TestMergeBms26BackfillPreservesAbsentAvg(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	labels := func(tag string) map[string]string {
		return map[string]string{"device": "S", "name": "BMS-1", "tag": tag}
	}
	last := []tsSeries{{Labels: labels("current_a"), Points: []tsPoint{{base, 1.5}}}}
	avg := []tsSeries{{Labels: labels("soc"), Points: []tsPoint{{base, 40}}}}
	got := mergeBms26Backfill(avg, last, nil)
	if len(got) != 1 || !approx(got[0].CurrentA, 1.5) || !approx(got[0].Soc, 40) {
		t.Fatalf("got=%+v", got)
	}
}

func TestRestoreWindowFullBucket(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 7, 30, 0, time.UTC)
	start, end := restoreWindow(now)
	if !end.Equal(time.Date(2026, 12, 20, 12, 5, 0, 0, time.UTC)) {
		t.Fatalf("end=%v", end)
	}
	// now - 60d = 21.10 12:07:30; floor=12:05; +5m = 12:10 (полный бакет).
	if !start.Equal(time.Date(2026, 10, 21, 12, 10, 0, 0, time.UTC)) {
		t.Fatalf("start=%v", start)
	}
}

func TestFillBms26MetaFallback(t *testing.T) {
	cur := map[string]bms26RestoreMeta{"S": {base: "", bmsType: "EnBMS"}}
	pg := map[string]bms26RestoreMeta{"S": {base: "ANT", bmsType: "old"}}
	sn := bms26Snapshot{Serial: "S"}
	fillBms26Meta(&sn, cur, pg)
	if sn.Base != "ANT" || sn.BmsType != "EnBMS" {
		t.Fatalf("base=%q bmsType=%q", sn.Base, sn.BmsType)
	}
}
