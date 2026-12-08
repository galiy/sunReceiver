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
	"fmt"
	"strings"
)

// Трактовка бинарного `alarm` (19 Б) контракта BMS по типу устройства.
// Раскладка — зеркало упаковки BMS-Receiver (malina-26): биты нумеруются от 0,
// setAlarmBit → a[bit/8] |= 1<<(bit%8) (LSB-first внутри байта).
//
// Поддерживаемые типы (docs/bms/<TYPE>.md):
//   - AntBMS-DSP (docs/bms/antbms-dsp.md):
//       биты 0..3   — код charge_mos (0..15)
//       биты 4..7   — код discharge_mos (0..15)
//       биты 8..11  — код balancer (0..10)
//       биты 12..27 — system log (статус, в тревоги не включается)
//   - EnBMS-RS485 (docs/bms/enbms-rs485.md):
//       биты 0..63   — ячейки, 16×4 (HVwarn, OVprot, LVwarn, UVprot)
//       биты 64..95  — температуры, 8×4 (тот же порядок)
//       биты 96..99  — одиночные warn (env, power, chargecurrent, customer)
//       биты 100..146— Ext_Bit Byte0..5 (Byte5 — биты 0..6)
//   - Growatt-Vektor (docs/bms/growatt-vektor.md):
//       биты 0..13 — warning 0x0022 (LSB-first); 14..15 — тип АКБ (не тревога)
//   - PACE-RS232/MODBUS/RS485(AB)/PYLON (docs/bms/pace-*.md):
//       биты 0..63   — ячейки, 16×4 (HVwarn, OVprot, LVwarn, UVprot)
//       биты 64..87  — температуры, 8×4 (тот же порядок)
//       биты 88..103 — Warning (16 бит)
//       биты 104..119— Protection (16 бит)
//       биты 120..135— Fault (16 бит)
//   - VOLTRONIC (docs/bms/voltronic.md):
//       биты 88..95   — warning (только документированные)
//       биты 104..135 — protection (только документированные)
//   - SCHNEIDER-ELECTRIC (docs/bms/se.md): алармов нет.
//
// Нормальные коды MOS AntBMS: charge 0/1/4/15, discharge 0/1/11/15,
// balancer 0/1/2/4. Остальные коды считаются авариями. Тексты — как у прежних
// BMS-страниц (переиспользуем те же функции/таблицы).

// alarmBit — установлен ли бит bit в 19-байтном alarm.
func alarmBit(a []int, bit int) bool {
	if bit < 0 || bit/8 >= len(a) {
		return false
	}
	return a[bit/8]&(1<<uint(bit%8)) != 0
}

// alarmNibble — 4-битное значение (nibble) начиная с бита base.
func alarmNibble(a []int, base int) int {
	v := 0
	for b := 0; b < 4; b++ {
		if alarmBit(a, base+b) {
			v |= 1 << uint(b)
		}
	}
	return v
}

// bmsSubtype — подтип в рамках единого контракта BMS26 (поле bms_type). От
// подтипа зависят раскладка тревог/защит/ошибок и наличие MOS-ключей.
type bmsSubtype string

const (
	bmsSubtypeAntDSP      bmsSubtype = "AntBMS-DSP"
	bmsSubtypeEnbmsRS485  bmsSubtype = "EnBMS-RS485"
	bmsSubtypeGrowatt     bmsSubtype = "Growatt-Vektor"
	bmsSubtypePaceRS232   bmsSubtype = "PACE-RS232"
	bmsSubtypePaceModbus  bmsSubtype = "PACE-MODBUS"
	bmsSubtypePaceRS485AB bmsSubtype = "PACE-RS485(AB)"
	bmsSubtypePacePylon   bmsSubtype = "PACE-PYLON"
	bmsSubtypeVoltronic   bmsSubtype = "VOLTRONIC"
	bmsSubtypeSE          bmsSubtype = "SCHNEIDER-ELECTRIC"
	bmsSubtypeUnknown     bmsSubtype = "unknown"
)

func bmsSubtypeOf(bmsType string) bmsSubtype {
	switch strings.TrimSpace(bmsType) {
	case string(bmsSubtypeAntDSP):
		return bmsSubtypeAntDSP
	case string(bmsSubtypeEnbmsRS485):
		return bmsSubtypeEnbmsRS485
	case string(bmsSubtypeGrowatt):
		return bmsSubtypeGrowatt
	case string(bmsSubtypePaceRS232):
		return bmsSubtypePaceRS232
	case string(bmsSubtypePaceModbus):
		return bmsSubtypePaceModbus
	case string(bmsSubtypePaceRS485AB):
		return bmsSubtypePaceRS485AB
	case string(bmsSubtypePacePylon):
		return bmsSubtypePacePylon
	case string(bmsSubtypeVoltronic):
		return bmsSubtypeVoltronic
	case string(bmsSubtypeSE):
		return bmsSubtypeSE
	default:
		return bmsSubtypeUnknown
	}
}

// isPace — типы с общей 152-битной раскладкой PACE.
func (s bmsSubtype) isPace() bool {
	switch s {
	case bmsSubtypePaceRS232, bmsSubtypePaceModbus, bmsSubtypePaceRS485AB, bmsSubtypePacePylon:
		return true
	}
	return false
}

// hasCellTempNibbles — типы с per-cell/per-temp нибблами в alarm (0..63 ячейки,
// 64..87 температуры): EnBMS и все PACE-типы.
func (s bmsSubtype) hasCellTempNibbles() bool {
	return s == bmsSubtypeEnbmsRS485 || s.isPace()
}

// decodeBms26Alarms типозависимо разбивает alarm на предупреждения (alarms),
// защиты (protections) и неисправности (malfunctions). У AntBMS отдельных
// «защит»/«неисправностей» нет — всё в alarms.
func decodeBms26Alarms(sn bms26Snapshot) (alarms, protections, malfunctions []string) {
	switch bmsSubtypeOf(sn.BmsType) {
	case bmsSubtypeAntDSP:
		return decodeAntBms26Alarms(sn.AlarmBytes), nil, nil
	case bmsSubtypeEnbmsRS485:
		a, p := decodeEnBms26Alarms(sn)
		return a, p, nil
	case bmsSubtypeGrowatt:
		return decodeGrowatt26Alarms(sn.AlarmBytes), nil, nil
	case bmsSubtypeVoltronic:
		a, p := decodeVoltronic26Alarms(sn.AlarmBytes)
		return a, p, nil
	case bmsSubtypePaceRS232, bmsSubtypePaceModbus, bmsSubtypePaceRS485AB, bmsSubtypePacePylon:
		return decodePace26Alarms(sn)
	default:
		return nil, nil, nil
	}
}

// decodeAntBms26Alarms — коды MOS (4 бита) AntBMS; system log не разбирается.
func decodeAntBms26Alarms(a []int) []string {
	charge := map[int]string{
		2: "Overvoltage protection", 3: "Over current protection", 5: "Total overpressure",
		6: "Battery overtemperature", 7: "Power overtemperature", 8: "Abnormal current",
		9: "Balanced line dropped", 10: "Motherboard overtemperature", 13: "Discharge tube abnormality",
	}
	disch := map[int]string{
		2: "Over-discharge protection", 3: "Over current protection", 5: "Total undervoltage",
		6: "Battery overtemperature", 7: "Power overtemperature", 8: "Abnormal current",
		9: "Balanced line dropped", 10: "Motherboard overtemperature", 12: "Short circuit protection",
		13: "Discharge tube abnormality", 14: "Start exception",
	}
	bal := map[int]string{3: "Balance overtemperature", 10: "Motherboard overtemperature"}
	var out []string
	pick := func(code int, m map[int]string) string {
		if s, ok := m[code]; ok {
			return s
		}
		return fmt.Sprintf("code %d", code)
	}
	// Нормальные состояния MOS, которые не являются аварией:
	// charge 0/1 (off/open), 4 (battery full), 15 (manually closed);
	// discharge 0/1, 11 (charge on), 15; balancer 0/1/2/4 — штатные режимы
	// балансировки. Незнакомые коды (в т.ч. 3 и 10 — перегрев) не теряем.
	if c := alarmNibble(a, 0); c >= 2 && c != 4 && c != 15 {
		out = append(out, "Charge: "+pick(c, charge))
	}
	if c := alarmNibble(a, 4); c >= 2 && c != 11 && c != 15 {
		out = append(out, "Discharge: "+pick(c, disch))
	}
	if c := alarmNibble(a, 8); c >= 2 && c != 2 && c != 4 {
		out = append(out, "Balance: "+pick(c, bal))
	}
	// System log (биты 12..27) — статусное слово (status/battery#/order/chg-dis),
	// а не код неисправности; в тревоги/историю ошибок не включаем.
	return out
}

// enbmsCellBitText/enbmsTempBitText — текст и класс (protect) по биту ниббла.
// Раскладка общая для EnBMS и PACE-типов (cells 0..63, temps 64..87).
var enbmsCellBitText = [4]struct {
	text string
	prot bool
}{
	{"высокое напряжение (предупреждение)", false},
	{"защита от перенапряжения", true},
	{"низкое напряжение (предупреждение)", false},
	{"защита от пониженного напряжения", true},
}

var enbmsTempBitText = [4]struct {
	text string
	prot bool
}{
	{"перегрев (предупреждение)", false},
	{"защита от перегрева", true},
	{"переохлаждение (предупреждение)", false},
	{"защита от переохлаждения", true},
}

// decodeEnBms26Alarms — ячейки/датчики (ниббл: 0/2 — warn, 1/3 — protect),
// одиночные warn (96..99), Ext_Bit Byte0..5 (Warn→alarms, Protect→protections).
func decodeEnBms26Alarms(sn bms26Snapshot) (alarms, protections []string) {
	a := sn.AlarmBytes
	for i := 0; i < sn.CellCount && i < 16; i++ {
		v := alarmNibble(a, i*4)
		for b := 0; b < 4; b++ {
			if v&(1<<uint(b)) == 0 {
				continue
			}
			msg := fmt.Sprintf("Ячейка %d: %s", i+1, enbmsCellBitText[b].text)
			if enbmsCellBitText[b].prot {
				protections = append(protections, msg)
			} else {
				alarms = append(alarms, msg)
			}
		}
	}
	for i := 0; i < sn.TempCount && i < 8; i++ {
		v := alarmNibble(a, 64+i*4)
		for b := 0; b < 4; b++ {
			if v&(1<<uint(b)) == 0 {
				continue
			}
			msg := fmt.Sprintf("Датчик %d: %s", i+1, enbmsTempBitText[b].text)
			if enbmsTempBitText[b].prot {
				protections = append(protections, msg)
			} else {
				alarms = append(alarms, msg)
			}
		}
	}
	single := map[int]string{
		96: "Температура среды: предупреждение",
		97: "Силовая часть: предупреждение",
		98: "Ток заряда: предупреждение",
		99: "Пользовательский вход: предупреждение",
	}
	for bit := 96; bit <= 99; bit++ {
		if alarmBit(a, bit) {
			alarms = append(alarms, single[bit])
		}
	}
	for by := 0; by < 6; by++ {
		grp, ok := enbmsExtGroups[by]
		if !ok {
			continue
		}
		for _, eb := range grp.bits {
			if !alarmBit(a, 100+by*8+eb.bit) {
				continue
			}
			switch eb.typ {
			case "Warn":
				alarms = append(alarms, eb.name)
			case "Protect":
				protections = append(protections, eb.name)
			}
		}
	}
	return alarms, protections
}

// growatt26Warn — warning-биты 0x0022 (биты 0..13, LSB-first).
var growatt26Warn = [...]string{
	"высокое напряжение (предупреждение)",
	"низкое напряжение (предупреждение)",
	"перенапряжение",
	"пониженное напряжение",
	"перегрузка по току",
	"ток заряда (предупреждение)",
	"перегрев батареи",
	"переохлаждение (предупреждение)",
	"перегрев батареи",
	"переохлаждение (предупреждение)",
	"перегрев силовой части",
	"температура среды (предупреждение)",
	"переохлаждение (предупреждение)",
	"низкое напряжение системы",
}

// decodeGrowatt26Alarms — Growatt: только warning-биты 0..13.
func decodeGrowatt26Alarms(a []int) []string {
	var out []string
	for bit, msg := range growatt26Warn {
		if alarmBit(a, bit) {
			out = append(out, msg)
		}
	}
	return out
}

// voltronic26Warn — документированные warning-биты 88..95.
var voltronic26Warn = [...]string{
	88: "перегрев батареи",
	89: "перенапряжение",
	90: "переохлаждение (предупреждение)",
	91: "ток заряда (предупреждение)",
	92: "перегрев батареи",
	93: "переохлаждение (предупреждение)",
	94: "перегрев силовой части",
	95: "пониженное напряжение",
}

// voltronic26Prot — документированные protection-биты 104..135 (116 — нет в
// карте). Индекс массива — смещение от 104.
var voltronic26Prot = [32]string{
	"перегрев батареи",                // 104
	"переохлаждение (предупреждение)", // 105
	"перенапряжение",                  // 106
	"ток заряда (предупреждение)",     // 107
	"перенапряжение",                  // 108
	"ток заряда (предупреждение)",     // 109
	"ток заряда (предупреждение)",     // 110
	"перегрузка по току",              // 111
	"перегрузка по току",              // 112
	"внешний",                         // 113
	"перегрев силовой части",          // 114
	"пониженное напряжение",           // 115
	"", // 116 — reserved (не показываем)
	"ток заряда (предупреждение)", // 117
	"внешний",          // 118
	"внешний",          // 119
	"перегрев батареи", // 120
	"переохлаждение (предупреждение)", // 121
	"перегрузка по току",              // 122
	"пониженное напряжение",           // 123
	"перегрев силовой части",          // 124
	"перегрузка по току",              // 125
	"перегрузка по току",              // 126
	"ток заряда (предупреждение)",     // 127
	"внешний",                   // 128
	"внешний",                   // 129
	"внешний",                   // 130
	"короткое замыкание",        // 131
	"перегрузка по току",        // 132
	"перенапряжение",            // 133
	"перегрев батареи",          // 134
	"низкое напряжение системы", // 135
}

// decodeVoltronic26Alarms — warnings 88..95, protections 104..135.
func decodeVoltronic26Alarms(a []int) (alarms, protections []string) {
	for bit := 88; bit <= 95; bit++ {
		if !alarmBit(a, bit) {
			continue
		}
		if msg := voltronic26Warn[bit]; msg != "" {
			alarms = append(alarms, fmt.Sprintf("%s (W%d)", msg, bit-87))
		}
	}
	for i, msg := range voltronic26Prot {
		if msg == "" || !alarmBit(a, 104+i) {
			continue
		}
		protections = append(protections, fmt.Sprintf("%s (P%d)", msg, i+1))
	}
	return alarms, protections
}

// PACE: warning/protection/fault регистры 88..103 / 104..119 / 120..135.
var pace26Warn = [16]string{
	"высокое напряжение (предупреждение)", // W1  — ячейка
	"низкое напряжение (предупреждение)",  // W2  — ячейка
	"перенапряжение",                      // W3
	"пониженное напряжение",               // W4
	"ток заряда (предупреждение)",         // W5
	"перегрузка по току",                  // W6
	"перегрев батареи",                    // W7
	"перегрев батареи",                    // W8
	"переохлаждение (предупреждение)",     // W9
	"переохлаждение (предупреждение)",     // W10
	"температура среды (предупреждение)",  // W11
	"температура среды (предупреждение)",  // W12
	"перегрев силовой части",              // W13
	"низкое напряжение системы",           // W14
	"внешний", // W15
	"внешний", // W16
}

var pace26Prot = [16]string{
	"защита от перенапряжения",           // P1  — ячейка
	"защита от пониженного напряжения",   // P2  — ячейка
	"перенапряжение",                     // P3
	"пониженное напряжение",              // P4
	"ток заряда (предупреждение)",        // P5
	"перегрузка по току",                 // P6
	"короткое замыкание",                 // P7
	"перенапряжение",                     // P8
	"перегрев батареи",                   // P9
	"перегрев батареи",                   // P10
	"переохлаждение (предупреждение)",    // P11
	"переохлаждение (предупреждение)",    // P12
	"перегрев силовой части",             // P13
	"температура среды (предупреждение)", // P14
	"переохлаждение (предупреждение)",    // P15
	"внешний", // P16
}

var pace26Fault = [16]string{
	"неисправность MOSFET",  // F1
	"датчик температуры",    // F2
	"неисправность ячейки",  // F3
	"сбой связи измерения",  // F4
	"состояние SOC/разряда", // F5
	"состояние MOSFET",      // F6
	"ограничитель",          // F7
	"внешний",               // F8
	"внешний",               // F9
	"внешний",               // F10
	"внешний",               // F11
	"внешний",               // F12
	"внешний",               // F13
	"внешний",               // F14
	"внешний",               // F15
	"внешний",               // F16
}

// decodePace26Alarms — PACE-раскладка: per-cell/temp нибблы + Warning/
// Protection/Fault регистры.
func decodePace26Alarms(sn bms26Snapshot) (alarms, protections, malfunctions []string) {
	a := sn.AlarmBytes
	for i := 0; i < sn.CellCount && i < 16; i++ {
		v := alarmNibble(a, i*4)
		for b := 0; b < 4; b++ {
			if v&(1<<uint(b)) == 0 {
				continue
			}
			msg := fmt.Sprintf("Ячейка %d: %s", i+1, enbmsCellBitText[b].text)
			if enbmsCellBitText[b].prot {
				protections = append(protections, msg)
			} else {
				alarms = append(alarms, msg)
			}
		}
	}
	for i := 0; i < sn.TempCount && i < 8; i++ {
		v := alarmNibble(a, 64+i*4)
		for b := 0; b < 4; b++ {
			if v&(1<<uint(b)) == 0 {
				continue
			}
			msg := fmt.Sprintf("Датчик %d: %s", i+1, enbmsTempBitText[b].text)
			if enbmsTempBitText[b].prot {
				protections = append(protections, msg)
			} else {
				alarms = append(alarms, msg)
			}
		}
	}
	for i := 0; i < 16; i++ {
		if alarmBit(a, 88+i) {
			alarms = append(alarms, fmt.Sprintf("%s (W%d)", pace26Warn[i], i+1))
		}
		if alarmBit(a, 104+i) {
			protections = append(protections, fmt.Sprintf("%s (P%d)", pace26Prot[i], i+1))
		}
		if alarmBit(a, 120+i) {
			malfunctions = append(malfunctions, fmt.Sprintf("%s (F%d)", pace26Fault[i], i+1))
		}
	}
	return alarms, protections, malfunctions
}

// bms26CellMasks возвращает по-ячеечные маски тревог (бит i = ячейка i+1):
// warn — предупреждение, prot — защита. Значимо только для типов с per-cell
// нибблами (EnBMS и PACE): биты ниббла ячейки 0=HVwarn, 1=OVprot, 2=LVwarn,
// 3=UVprot; для AntBMS/Growatt/VOLTRONIC/SE — нули.
func bms26CellMasks(sn bms26Snapshot) (warn, prot uint32) {
	if !bmsSubtypeOf(sn.BmsType).hasCellTempNibbles() {
		return 0, 0
	}
	n := sn.CellCount
	if n > 32 {
		n = 32
	}
	for i := 0; i < n; i++ {
		v := alarmNibble(sn.AlarmBytes, i*4)
		if v&0x1 != 0 || v&0x4 != 0 {
			warn |= 1 << uint(i)
		}
		if v&0x2 != 0 || v&0x8 != 0 {
			prot |= 1 << uint(i)
		}
	}
	return warn, prot
}

// bms26TempMasks — по-датчиковые маски (бит i = датчик i+1): warn/prot.
// Только типы с per-temp нибблами (EnBMS и PACE): 0=перегрев warn, 1=защита от
// перегрева, 2=переохлаждение warn, 3=защита от переохлаждения; иначе нули.
func bms26TempMasks(sn bms26Snapshot) (warn, prot uint32) {
	if !bmsSubtypeOf(sn.BmsType).hasCellTempNibbles() {
		return 0, 0
	}
	n := sn.TempCount
	if n > 8 {
		n = 8
	}
	for i := 0; i < n; i++ {
		v := alarmNibble(sn.AlarmBytes, 64+i*4)
		if v&0x1 != 0 || v&0x4 != 0 {
			warn |= 1 << uint(i)
		}
		if v&0x2 != 0 || v&0x8 != 0 {
			prot |= 1 << uint(i)
		}
	}
	return warn, prot
}
