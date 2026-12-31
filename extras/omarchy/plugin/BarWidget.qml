import QtQuick
import Quickshell
import Quickshell.Io
import qs.Commons
import qs.Commons as Commons
import qs.Ui

BarWidget {
  id: root
  moduleName: "krishlinuxpc.mwb"
  implicitWidth: button.implicitWidth
  implicitHeight: button.implicitHeight

  property bool popupOpen: false
  property bool serviceActive: false
  property string mwbState: "stopped"
  property string remoteName: ""
  property string hostAddr: ""
  property string edgeSide: "right"
  property string cursorOwner: "local"
  property string _statusBuf: ""

  readonly property bool isConnected: mwbState === "connected"
  readonly property bool isConnecting: mwbState === "connecting"
  readonly property bool isListening: mwbState === "listening"
  readonly property bool isFailed: mwbState === "failed"

  readonly property string ctlBin: Quickshell.env("HOME") + "/.local/bin/mwb-ctl"

  Commons.Translations {
    id: strings
    directory: Qt.resolvedUrl("i18n")
  }

  function sanitizePlain(value) {
    return String(value || "").replace(/[<>&]/g, "").trim().slice(0, 64)
  }

  function statusLabel() {
    if (mwbState === "connected") return strings.t("status.connected")
    if (mwbState === "connecting") return strings.t("status.connecting")
    if (mwbState === "listening") return strings.t("status.listening")
    if (mwbState === "failed") return strings.t("status.failed")
    return strings.t("status.stopped")
  }

  function buildTooltip() {
    var peer = sanitizePlain(remoteName !== "" ? remoteName : (hostAddr !== "" ? hostAddr : "laptop"))
    if (mwbState === "connected") return strings.t("tooltip.connected").arg(peer)
    if (mwbState === "connecting") return strings.t("tooltip.connecting").arg(peer)
    if (mwbState === "listening") return strings.t("tooltip.listening")
    if (mwbState === "failed") return strings.t("tooltip.failed")
    return strings.t("tooltip.stopped")
  }

  function close() {
    popupOpen = false
  }

  function openPopup() {
    popupOpen = true
    refreshStatus()
  }

  function togglePopup() {
    popupOpen = !popupOpen
    if (popupOpen) refreshStatus()
  }

  function refreshStatus() {
    if (statusProc.running) return
    _statusBuf = ""
    statusProc.command = [ctlBin, "status"]
    statusProc.running = true
  }

  function doReconnect() {
    if (actionProc.running) return
    mwbState = "connecting"
    serviceActive = true
    actionProc.command = [ctlBin, "reconnect"]
    actionProc.running = true
  }

  function doStop() {
    if (actionProc.running) return
    mwbState = "stopped"
    serviceActive = false
    actionProc.command = [ctlBin, "stop"]
    actionProc.running = true
  }

  ShellIpc {
    target: "krishlinuxpc.mwb"
    function open(): void { root.openPopup() }
    function close(): void { root.close() }
    function show(): void { root.openPopup() }
    function hide(): void { root.close() }
    function toggle(): void { root.togglePopup() }
    function reconnect(): string { root.doReconnect(); return "ok" }
    function stop(): string { root.doStop(); return "ok" }
    function status(): string { return root.mwbState }
  }

  Process {
    id: statusProc
    stdout: SplitParser {
      onRead: function(data) {
        root._statusBuf += data
      }
    }
    onExited: function(code) {
      if (code !== 0 || root._statusBuf.trim() === "") return
      try {
        var parsed = JSON.parse(root._statusBuf)
        root.serviceActive = parsed.active === true
        root.mwbState = root.sanitizePlain(parsed.state || "stopped")
        root.remoteName = root.sanitizePlain(parsed.remote || "")
        root.hostAddr = root.sanitizePlain(parsed.host || "")
        root.edgeSide = root.sanitizePlain(parsed.edge || "right")
        root.cursorOwner = root.sanitizePlain(parsed.cursor || "local")
      } catch (e) {
        // Ignore malformed status snapshot; next poll will refresh.
      }
    }
  }

  Process {
    id: actionProc
    onExited: {
      refreshAfterAction.restart()
    }
  }

  Timer {
    id: refreshAfterAction
    interval: 450
    repeat: false
    onTriggered: root.refreshStatus()
  }

  Timer {
    id: pollTimer
    interval: root.popupOpen || root.isConnecting ? 1500 : 4000
    running: true
    repeat: true
    triggeredOnStart: true
    onTriggered: root.refreshStatus()
  }

  WidgetButton {
    id: button
    anchors.fill: parent
    bar: root.bar
    text: strings.t("button.label")
    dimmed: !root.isConnected
    active: root.isFailed
    tooltipText: root.buildTooltip()
    onPressed: function(mouseButton) {
      if (mouseButton === Qt.RightButton) {
        root.doReconnect()
      } else if (mouseButton === Qt.LeftButton) {
        root.togglePopup()
      }
    }
  }

  PopupCard {
    id: popup
    anchorItem: root
    bar: root.bar
    owner: root
    open: root.popupOpen
    contentWidth: popup.fittedContentWidth(Style.space(250))
    contentHeight: popup.fittedContentHeight(column.implicitHeight)

    Column {
      id: column
      width: parent.width
      spacing: Style.space(6)

      Row {
        width: parent.width
        spacing: Style.space(8)

        Text {
          textFormat: Text.PlainText
          text: strings.t("title")
          color: Commons.Color.popups.text
          font.family: Style.font.family
          font.pixelSize: Style.font.subtitle
          font.bold: true
        }
      }

      Text {
        width: parent.width
        textFormat: Text.PlainText
        text: root.statusLabel() + (root.isConnected && root.remoteName !== "" ? (" · " + root.remoteName) : "")
        color: root.isConnected ? Commons.Color.accent : (root.isFailed ? Commons.Color.urgent : Commons.Color.popups.text)
        font.family: Style.font.family
        font.pixelSize: Style.font.body
        font.bold: root.isConnected
        elide: Text.ElideRight
      }

      Text {
        visible: root.hostAddr !== ""
        width: parent.width
        textFormat: Text.PlainText
        text: root.isListening
          ? strings.t("detail.listeningHint")
          : (root.isConnected
              ? (root.cursorOwner === "remote"
                  ? strings.t("detail.cursorRemote").arg(root.remoteName !== "" ? root.remoteName : root.hostAddr)
                  : strings.t("detail.cursorLocal"))
              : strings.t("detail.host").arg(root.hostAddr))
        color: Qt.darker(Commons.Color.popups.text, 1.35)
        font.family: Style.font.family
        font.pixelSize: Style.font.bodySmall
        elide: Text.ElideRight
      }

      Text {
        width: parent.width
        textFormat: Text.PlainText
        text: strings.t("detail.layout").arg(root.edgeSide)
        color: Qt.darker(Commons.Color.popups.text, 1.45)
        font.family: Style.font.family
        font.pixelSize: Style.font.bodySmall
        elide: Text.ElideRight
      }

      Rectangle {
        width: parent.width
        height: 1
        color: Qt.rgba(Commons.Color.popups.text.r, Commons.Color.popups.text.g, Commons.Color.popups.text.b, 0.14)
      }

      PopupMenuRow {
        width: parent.width
        text: root.serviceActive ? strings.t("action.reconnect") : strings.t("action.start")
        onTriggered: {
          root.doReconnect()
        }
      }

      PopupMenuRow {
        width: parent.width
        visible: root.serviceActive
        text: strings.t("action.stop")
        onTriggered: {
          root.doStop()
        }
      }
    }
  }
}
