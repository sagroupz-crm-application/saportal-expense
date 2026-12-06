package handler

import (
	"testing"

	"expense/services"
)

func TestMileageRoundTripAndRounding(t *testing.T) {
	if got := mileageTotalKm(12.345, true); got != 24.69 {
		t.Fatalf("round-trip km = %v, want 24.69", got)
	}
	if got := mileageAmount(24.69, 8.335); got != 205.79 {
		t.Fatalf("mileage amount = %v, want 205.79", got)
	}
	if got := mileageTotalKm(10, false); got != 10 {
		t.Fatalf("one-way km = %v, want 10", got)
	}
}

func TestManualMileageValidation(t *testing.T) {
	valid := manualExpenseRequest{Type: "travel", Km: 18.25, Vehicle: "car", Purpose: "Client visit", RoundTrip: true}
	if err := normalizeManualExpense(&valid); err != nil {
		t.Fatalf("valid mileage rejected: %v", err)
	}
	if valid.Currency != "INR" || valid.PaymentMode != "personal_cash_card" || valid.SpentOn == "" {
		t.Fatalf("defaults not applied: %+v", valid)
	}

	for name, request := range map[string]manualExpenseRequest{
		"zero distance": {Type: "travel", Km: 0, Vehicle: "car", Purpose: "Client visit"},
		"long distance": {Type: "travel", Km: 2001, Vehicle: "car", Purpose: "Client visit"},
		"bad vehicle":   {Type: "travel", Km: 10, Vehicle: "bus", Purpose: "Client visit"},
		"no purpose":    {Type: "travel", Km: 10, Vehicle: "car"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := normalizeManualExpense(&request); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestGeneralExpenseValidation(t *testing.T) {
	request := manualExpenseRequest{
		Type: "meal", Amount: 450.756, Currency: "inr", Purpose: "  Client lunch  ",
		Km: 99, Vehicle: "car", RoundTrip: true, StartLocation: "should be cleared",
	}
	if err := normalizeManualExpense(&request); err != nil {
		t.Fatalf("valid general expense rejected: %v", err)
	}
	if request.Currency != "INR" || request.Purpose != "Client lunch" || request.Km != 0 || request.Vehicle != "" || request.RoundTrip {
		t.Fatalf("general expense was not normalized: %+v", request)
	}
	request.Amount = 0
	if err := normalizeManualExpense(&request); err == nil {
		t.Fatal("zero amount should be rejected")
	}
}

func TestGeneralExpenseRejectsInvalidMetadata(t *testing.T) {
	for name, request := range map[string]manualExpenseRequest{
		"currency": {Type: "other", Amount: 10, Currency: "IN1", Purpose: "Office supplies"},
		"payment":  {Type: "other", Amount: 10, PaymentMode: "unknown", Purpose: "Office supplies"},
		"date":     {Type: "other", Amount: 10, SpentOn: "02/12/2026", Purpose: "Office supplies"},
		"type":     {Type: "gift", Amount: 10, Purpose: "Unsupported"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := normalizeManualExpense(&request); err == nil {
				t.Fatal("expected validation error")
			} else if _, ok := err.(*services.APIError); !ok {
				t.Fatalf("expected API error, got %T", err)
			}
		})
	}
}
