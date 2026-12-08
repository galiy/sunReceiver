package main

import "testing"

func setBits(a []int, base, n, val int) {
	for b := 0; b < n; b++ {
		if val&(1<<uint(b)) != 0 {
			a[(base+b)/8] |= 1 << uint((base+b)%8)
		}
	}
}

func TestDecodeBms26AlarmsAnt(t *testing.T) {
	a := make([]int, 19)
	setBits(a, 0, 4, 2) // charge code 2 → overvoltage protection
	setBits(a, 4, 4, 1) // discharge code 1 → норма
	out := decodeAntBms26Alarms(a)
	if len(out) != 1 || out[0] != "Charge: Overvoltage protection" {
		t.Fatalf("ant alarms=%v", out)
	}
	// system log — статусное слово, а не авария.
	a2 := make([]int, 19)
	setBits(a2, 12, 16, 1)
	if out2 := decodeAntBms26Alarms(a2); len(out2) != 0 {
		t.Fatalf("ant syslog не должен быть аварией: %v", out2)
	}
}

func TestDecodeBms26AlarmsAntNormalStates(t *testing.T) {
	a := make([]int, 19)
	setBits(a, 0, 4, 4)  // charge: battery full — норма
	setBits(a, 4, 4, 11) // discharge: charge on — норма
	setBits(a, 8, 4, 2)  // balancer: charge differential pressure balance — норма
	if out := decodeAntBms26Alarms(a); len(out) != 0 {
		t.Fatalf("нормальные состояния не должны быть авариями: %v", out)
	}
	a = make([]int, 19)
	setBits(a, 8, 4, 3) // balancer: over temperature — авария
	if out := decodeAntBms26Alarms(a); len(out) != 1 || out[0] != "Balance: Balance overtemperature" {
		t.Fatalf("перегрев балансира: %v", out)
	}
}

func TestDecodeBms26AlarmsEn(t *testing.T) {
	sn := bms26Snapshot{CellCount: 2, TempCount: 1, BmsType: "EnBMS-RS485", AlarmBytes: make([]int, 19)}
	setBits(sn.AlarmBytes, 0, 4, 1) // ячейка1: высокое напряжение (warn)
	// Ext_Bit Byte1 (группа 1) бит0 → "Ячейка: превышение напряжения"
	sn.AlarmBytes[(100+1*8+0)/8] |= 1 << uint((100+1*8+0)%8)
	alarms, prot := decodeEnBms26Alarms(sn)
	got := map[string]bool{}
	for _, s := range alarms {
		got[s] = true
	}
	if !got["Ячейка 1: высокое напряжение (предупреждение)"] {
		t.Fatalf("нет тревоги ячейки: %v", alarms)
	}
	if !got["Ячейка: превышение напряжения"] {
		t.Fatalf("нет Ext_Bit тревоги: %v", alarms)
	}
	if len(prot) != 0 {
		t.Fatalf("защит быть не должно: %v", prot)
	}
}

func TestDecodeBms26AlarmsDispatch(t *testing.T) {
	if a, p, m := decodeBms26Alarms(bms26Snapshot{BmsType: "unknown", AlarmBytes: make([]int, 19)}); a != nil || p != nil || m != nil {
		t.Fatal("неизвестный тип — без тревог")
	}
}

func TestDecodeBms26AlarmsGrowatt(t *testing.T) {
	a := make([]int, 19)
	setBits(a, 0, 4, 0xF) // warning bits 0..3
	alarms, prot, malf := decodeBms26Alarms(bms26Snapshot{BmsType: "Growatt-Vektor", AlarmBytes: a})
	if len(alarms) != 4 || prot != nil || malf != nil {
		t.Fatalf("growatt alarms=%v prot=%v malf=%v", alarms, prot, malf)
	}
}

func TestDecodeBms26AlarmsPace(t *testing.T) {
	sn := bms26Snapshot{CellCount: 2, TempCount: 1, BmsType: "PACE-MODBUS", AlarmBytes: make([]int, 19)}
	setBits(sn.AlarmBytes, 0, 4, 1)            // ячейка1: HVwarn
	setBits(sn.AlarmBytes, 4, 4, 2)            // ячейка2: OVprot
	sn.AlarmBytes[(88)/8] |= 1 << uint(88%8)   // Warning W1
	sn.AlarmBytes[(104)/8] |= 1 << uint(104%8) // Protection P1
	sn.AlarmBytes[(120)/8] |= 1 << uint(120%8) // Fault F1
	alarms, prot, malf := decodeBms26Alarms(sn)
	has := func(list []string, want string) bool {
		for _, s := range list {
			if s == want {
				return true
			}
		}
		return false
	}
	if !has(alarms, "Ячейка 1: высокое напряжение (предупреждение)") {
		t.Fatalf("pace alarms=%v", alarms)
	}
	if !has(prot, "Ячейка 2: защита от перенапряжения") {
		t.Fatalf("pace prot=%v", prot)
	}
	if !has(malf, "неисправность MOSFET (F1)") {
		t.Fatalf("pace malf=%v", malf)
	}
	w, p := bms26CellMasks(sn)
	if w != 0x1 || p != 0x2 {
		t.Fatalf("pace cell masks warn=%#x prot=%#x", w, p)
	}
}

func TestDecodeBms26AlarmsVoltronic(t *testing.T) {
	sn := bms26Snapshot{BmsType: "VOLTRONIC", AlarmBytes: make([]int, 19)}
	sn.AlarmBytes[88/8] |= 1 << uint(88%8)   // W1
	sn.AlarmBytes[131/8] |= 1 << uint(131%8) // P28 short_circuit
	alarms, prot, malf := decodeBms26Alarms(sn)
	if len(alarms) != 1 || alarms[0] != "перегрев батареи (W1)" {
		t.Fatalf("voltronic alarms=%v", alarms)
	}
	if len(prot) != 1 || prot[0] != "короткое замыкание (P28)" {
		t.Fatalf("voltronic prot=%v", prot)
	}
	if malf != nil {
		t.Fatalf("voltronic malf=%v", malf)
	}
}

func TestDecodeBms26AlarmsSE(t *testing.T) {
	if a, p, m := decodeBms26Alarms(bms26Snapshot{BmsType: "SCHNEIDER-ELECTRIC", AlarmBytes: make([]int, 19)}); a != nil || p != nil || m != nil {
		t.Fatalf("SE без алармов: %v %v %v", a, p, m)
	}
}

func TestBms26CellMasks(t *testing.T) {
	sn := bms26Snapshot{BmsType: "EnBMS-RS485", CellCount: 3, AlarmBytes: make([]int, 19)}
	setBits(sn.AlarmBytes, 0, 4, 2)   // ячейка1: protect (OVprot)
	setBits(sn.AlarmBytes, 2*4, 4, 1) // ячейка3: warn (HVwarn)
	w, p := bms26CellMasks(sn)
	if p != 0x1 {
		t.Fatalf("prot mask=%#x want 0x1", p)
	}
	if w != 0x4 {
		t.Fatalf("warn mask=%#x want 0x4", w)
	}
	// ANT: масок нет
	if w2, p2 := bms26CellMasks(bms26Snapshot{BmsType: "AntBMS-DSP", CellCount: 2, AlarmBytes: make([]int, 19)}); w2 != 0 || p2 != 0 {
		t.Fatal("ant не должен давать per-cell масок")
	}
}

func TestDecodeBms26ProtectionsEn(t *testing.T) {
	sn := bms26Snapshot{CellCount: 1, BmsType: "EnBMS-RS485", AlarmBytes: make([]int, 19)}
	setBits(sn.AlarmBytes, 1, 4, 1) // ячейка1, бит1 ниббла = OVprot
	alarms, prot := decodeEnBms26Alarms(sn)
	if len(alarms) != 0 {
		t.Fatalf("alarms=%v, want пусто", alarms)
	}
	if len(prot) != 1 || prot[0] != "Ячейка 1: защита от перенапряжения" {
		t.Fatalf("prot=%v", prot)
	}
}
