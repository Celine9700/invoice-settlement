// SPDX-License-Identifier: MIT
pragma solidity 0.8.36;

/// Test double only: a cash token that misbehaves during transferFrom.
contract HostileCash {
    enum Mode { ReturnFalse, Reenter }

    Mode public mode;
    bytes public payload;
    bool public reentryAttempted;
    bool public reentrySucceeded;
    bytes4 public reentryError;

    constructor(Mode m) {
        mode = m;
    }

    function setPayload(bytes calldata p) external {
        payload = p;
    }

    function balanceOf(address) external pure returns (uint256) {
        return type(uint256).max;
    }

    function transferFrom(address, address, uint256) external returns (bool) {
        if (mode == Mode.ReturnFalse) return false;
        reentryAttempted = true;
        (bool ok, bytes memory ret) = msg.sender.call(payload);
        reentrySucceeded = ok;
        if (!ok && ret.length >= 4) reentryError = bytes4(ret);
        return true;
    }
}
