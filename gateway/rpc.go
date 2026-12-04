package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"time"
)

// rpcd checks the LuCI session ACL before invoking the executable plugin.
func runRPC(args []string, in io.Reader, out io.Writer) error {
	encoder := json.NewEncoder(out)
	methods := map[string]map[string]string{
		"maintenance_set": {"mac": "str", "ip": "str", "login": "bool"}, "maintenance_remove": {"mac": "str"},
		"status": {}, "disconnect": {"mac": "str"},
		"claim_accept": {"id": "str"}, "claim_reject": {"id": "str"},
	}
	if len(args) == 1 && args[0] == "list" {
		return encoder.Encode(methods)
	}
	if len(args) != 2 || args[0] != "call" {
		return errors.New("expected rpcd list or call")
	}
	var params struct {
		MAC   string
		ID    string
		IP    string
		Login bool
	}
	if err := json.NewDecoder(io.LimitReader(in, 16384)).Decode(&params); err != nil {
		return err
	}
	req := request{Action: args[1]}
	switch args[1] {
	case "maintenance_set":
		req.IP, _ = netip.ParseAddr(params.IP)
		req.Value = params.MAC
		req.Login = params.Login
	case "maintenance_remove":
		req.Value = params.MAC
	case "status":
	case "disconnect":
		mac, ok := macAddress(params.MAC)
		if !ok {
			return encoder.Encode(reply{Error: "INVALID_MAC"})
		}
		req.Value = mac
	case "claim_accept", "claim_reject":
		if len(params.ID) != 48 {
			return encoder.Encode(reply{Error: "CLAIM_NOT_FOUND"})
		}
		req.Value = params.ID
		req.Action = "claim-accept"
		if args[1] == "claim_reject" {
			req.Action = "claim-reject"
		}
	default:
		return errors.New("unknown RPC method")
	}
	cfg, err := loadConfig(configPath)
	if err != nil {
		return encoder.Encode(reply{Error: "INVALID_CONFIG"})
	}
	if !cfg.Enabled {
		return encoder.Encode(reply{Error: "SERVICE_DISABLED"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	result, err := call(ctx, socketPath(cfg, true), req)
	if err != nil {
		return encoder.Encode(reply{Error: "SERVICE_UNAVAILABLE"})
	}
	return encoder.Encode(result)
}
