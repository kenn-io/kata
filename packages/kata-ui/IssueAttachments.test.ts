// @vitest-environment jsdom
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { createRawSnippet } from "svelte";
import { afterEach, beforeEach, expect, it, vi, type Mock } from "vitest";
import IssueAttachments from "./src/components/IssueAttachments.svelte";

const id = "01JB3Z6V2K8M4Q9T1X5W7Y0RNA";
const entry = {
  name: "screen.png",
  media_type: "image/png",
  size: 12,
  docbank_version: "6f1c2e8a-2222-4222-8222-222222222222",
};
let createObjectURL: Mock<typeof URL.createObjectURL>;
let revokeObjectURL: Mock<typeof URL.revokeObjectURL>;
beforeEach(() => {
  createObjectURL = vi.fn(() => "blob:preview");
  revokeObjectURL = vi.fn();
  vi.stubGlobal(
    "URL",
    Object.assign(URL, { createObjectURL, revokeObjectURL }),
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});
it("loads image previews through the host fetch and revokes URLs on unmount", async () => {
  const fetchAttachment = vi.fn(
    async () => new Blob(["image"], { type: "image/png" }),
  );
  const result = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/api/v1/projects/7/issues/abc4/attachments",
    fetchAttachment,
  });
  expect(
    screen
      .getByRole("button", { name: "Preview screen.png" })
      .textContent?.trim(),
  ).toBe("Preview");
  expect(
    screen
      .getByRole("button", { name: "Download screen.png" })
      .textContent?.trim(),
  ).toBe("Download");
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() =>
    expect(fetchAttachment).toHaveBeenCalledWith(
      `/api/v1/projects/7/issues/abc4/attachments/${id}/content`,
    ),
  );
  await waitFor(() =>
    expect(screen.getByAltText("screen.png").getAttribute("src")).toBe(
      "blob:preview",
    ),
  );
  result.unmount();
  expect(revokeObjectURL).toHaveBeenCalledWith("blob:preview");
});

it("discards an open preview when only its origin changes", async () => {
  const { rerender } = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: { ...entry, origin: "spoke-one" } },
    baseURL: "/attachments",
    fetchAttachment: vi.fn(async () => new Blob(["image"])),
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() => expect(screen.getByAltText("screen.png")).toBeTruthy());
  await rerender({ attachments: { [id]: { ...entry, origin: "spoke-two" } } });
  await waitFor(() =>
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:preview"),
  );
  expect(screen.queryByAltText("screen.png")).toBeNull();
});

it("revokes previews when attachments become unavailable", async () => {
  createObjectURL.mockReturnValueOnce("blob:new-origin");
  const { rerender } = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    fetchAttachment: vi.fn(
      async () => new Blob(["image"], { type: "image/png" }),
    ),
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() =>
    expect(screen.getByAltText("screen.png").getAttribute("src")).toBe(
      "blob:new-origin",
    ),
  );
  await rerender({ attachmentsEnabled: false });
  await waitFor(() =>
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:new-origin"),
  );
  expect(screen.queryByAltText("screen.png")).toBeNull();
  await rerender({ attachmentsEnabled: true });
  expect(
    screen.getByRole("button", { name: "Preview screen.png" }),
  ).toBeTruthy();
});

it.each([
  { action: "Preview", name: "screen.png", media_type: "image/png" },
  { action: "Play", name: "clip.mp4", media_type: "video/mp4" },
  { action: "Download", name: "screen.png", media_type: "image/png" },
])(
  "allows $action with read authority while writes are disabled",
  async ({ action, name, media_type }) => {
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    const fetchAttachment = vi.fn(async () => new Blob(["file"]));
    render(IssueAttachments, {
      attachmentsEnabled: true,
      attachments: { [id]: { ...entry, name, media_type } },
      baseURL: "/attachments",
      actionsDisabled: true,
      fetchAttachment,
    });
    const button = screen.getByRole<HTMLButtonElement>("button", {
      name: `${action} ${name}`,
    });
    expect(button.disabled).toBe(false);
    await fireEvent.click(button);
    await waitFor(() =>
      expect(fetchAttachment).toHaveBeenCalledWith(
        `/attachments/${id}/content`,
      ),
    );
  },
);
it("caps image previews at 20 MiB and copies the CLI command above 100 MiB", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
  render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: {
      [id.slice(0, -1) + "B"]: { ...entry, size: 21 << 20 },
      [id.slice(0, -1) + "C"]: { ...entry, name: "large.png", size: 101 << 20 },
    },
    baseURL: "/attachments",
    issueRef: "example project#abcd",
    fetchAttachment: vi.fn(),
  });
  expect(screen.queryByRole("button", { name: /Preview/ })).toBeNull();
  const command = `kata docbank attachments get 'example project#abcd' ${id.slice(0, -1)}C`;
  await fireEvent.click(
    screen.getByRole("button", {
      name: `Copy download command for large.png: ${command}`,
    }),
  );
  expect(writeText).toHaveBeenCalledWith(command);
});
it("shows an unavailable state while preserving name, type and size", async () => {
  render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    fetchAttachment: async () => {
      throw new Error("docbank_not_configured");
    },
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() =>
    expect(screen.getByText("Kata isn't connected to Docbank.")).toBeTruthy(),
  );
  expect(screen.getByText("screen.png")).toBeTruthy();
  expect(screen.getByText("12 B · PNG image")).toBeTruthy();
});
it("uploads the selected batch through a refresh and shows per-file progress and errors", async () => {
  let finish!: () => void;
  const uploadAttachment = vi
    .fn()
    .mockImplementationOnce(
      () =>
        new Promise<void>((resolve) => {
          finish = resolve;
        }),
    )
    .mockRejectedValueOnce(new Error("attachment_too_large"));
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    baseURL: "/attachments",
    uploadAttachment,
  });
  const files = [
    new File(["image"], "shot.png"),
    new File(["video"], "clip.mp4"),
  ];
  const input = view.container.querySelector('input[type="file"]')!;
  await fireEvent.change(input, { target: { files } });
  await waitFor(() =>
    expect(screen.getByText("shot.png uploading")).toBeTruthy(),
  );
  expect(screen.getByText("clip.mp4 queued")).toBeTruthy();
  expect(
    screen
      .getByRole("button", { name: "Attach files" })
      .hasAttribute("disabled"),
  ).toBe(true);
  await view.rerender({
    attachments: { [id]: { ...entry, name: "shot.png", size: files[0]!.size } },
  });
  expect(screen.getByText("shot.png")).toBeTruthy();
  expect(screen.getByText("shot.png uploading")).toBeTruthy();
  expect(screen.getByText("clip.mp4 queued")).toBeTruthy();
  finish();
  await waitFor(() => expect(uploadAttachment).toHaveBeenCalledTimes(2));
  expect(uploadAttachment).toHaveBeenNthCalledWith(1, files[0]);
  expect(uploadAttachment).toHaveBeenNthCalledWith(2, files[1]);
  await waitFor(() =>
    expect(screen.getByRole("alert").textContent).toContain(
      "clip.mp4 attachment_too_large",
    ),
  );
  expect(
    screen
      .getByRole("button", { name: "Attach files" })
      .hasAttribute("disabled"),
  ).toBe(false);
});

it("plays a video with a typed blob and revokes it when context changes", async () => {
  const media_type = "video/quicktime";
  const fetchAttachment = vi.fn(
    async () => new Blob(["video"], { type: "application/octet-stream" }),
  );
  const { container, rerender } = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: {
      [id]: { ...entry, name: "clip", media_type, size: 100 << 20 },
    },
    baseURL: "/attachments",
    fetchAttachment,
  });
  await fireEvent.click(screen.getByRole("button", { name: "Play clip" }));
  await waitFor(() =>
    expect(container.querySelector("video")?.getAttribute("src")).toBe(
      "blob:preview",
    ),
  );
  const video = container.querySelector("video")!;
  expect(
    screen.getByRole("button", { name: "Open video in expanded view" }),
  ).toBeTruthy();
  expect(video.preload).toBe("metadata");
  const blob = createObjectURL.mock.calls[0]![0] as Blob;
  expect(blob.type).toBe(media_type);
  await rerender({ baseURL: "/other-issue/attachments" });
  expect(revokeObjectURL).toHaveBeenCalledWith("blob:preview");
  expect(container.querySelector("video")).toBeNull();
});
it("keeps file details without actions when Docbank is unavailable", () => {
  render(IssueAttachments, {
    attachments: { [id]: entry },
    baseURL: "/attachments",
    attachmentsEnabled: false,
    fetchAttachment: vi.fn(),
    uploadAttachment: vi.fn(),
  });
  expect(screen.getByText("screen.png")).toBeTruthy();
  expect(screen.getByText("12 B · PNG image")).toBeTruthy();
  expect(screen.queryByRole("button")).toBeNull();
});

it("keeps an open video when another attachment changes and revokes removed or replaced references", async () => {
  createObjectURL
    .mockReturnValueOnce("blob:video")
    .mockReturnValueOnce("blob:download")
    .mockReturnValueOnce("blob:image");
  const click = vi
    .spyOn(HTMLAnchorElement.prototype, "click")
    .mockImplementation(() => {});
  let finishDownload!: (blob: Blob) => void;
  const fetchAttachment = vi
    .fn()
    .mockResolvedValueOnce(new Blob(["video"]))
    .mockImplementationOnce(
      () =>
        new Promise<Blob>((resolve) => {
          finishDownload = resolve;
        }),
    )
    .mockResolvedValueOnce(new Blob(["image"]));
  const videoEntry = { ...entry, name: "clip.mp4", media_type: "video/mp4" };
  const otherID = id.slice(0, -1) + "B";
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: videoEntry },
    baseURL: "/attachments",
    fetchAttachment,
  });
  await fireEvent.click(screen.getByRole("button", { name: "Play clip.mp4" }));
  await waitFor(() =>
    expect(view.container.querySelector("video")).toBeTruthy(),
  );
  const video = view.container.querySelector("video")!;
  await fireEvent.click(
    screen.getByRole("button", { name: "Download clip.mp4" }),
  );
  await waitFor(() => expect(fetchAttachment).toHaveBeenCalledTimes(2));
  await view.rerender({ attachments: { [id]: { ...videoEntry } } });
  expect(view.container.querySelector("video")).toBe(video);
  expect(revokeObjectURL).not.toHaveBeenCalled();
  finishDownload(new Blob(["download"]));
  await waitFor(() => expect(click).toHaveBeenCalledOnce());
  expect(click.mock.instances[0]).toHaveProperty("download", "clip.mp4");
  expect(click.mock.instances[0]).toHaveProperty("href", "blob:download");
  await waitFor(() =>
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:download"),
  );
  revokeObjectURL.mockClear();
  const reordered = { ...videoEntry };
  await view.rerender({ attachments: { [id]: reordered, [otherID]: entry } });
  expect(view.container.querySelector("video")).toBe(video);
  expect(revokeObjectURL).not.toHaveBeenCalled();
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() => expect(screen.getByAltText("screen.png")).toBeTruthy());
  await view.rerender({
    attachments: { [id]: videoEntry },
  });
  expect(view.container.querySelector("video")).toBe(video);
  expect(revokeObjectURL).toHaveBeenCalledTimes(1);
  expect(revokeObjectURL).toHaveBeenCalledWith("blob:image");
  expect(revokeObjectURL).not.toHaveBeenCalledWith("blob:video");
  expect(screen.queryByAltText("screen.png")).toBeNull();
  await view.rerender({ attachments: { [id]: { ...videoEntry, size: 13 } } });
  expect(view.container.querySelector("video")).toBeNull();
  expect(revokeObjectURL).toHaveBeenCalledTimes(2);
  expect(revokeObjectURL).toHaveBeenCalledWith("blob:video");
});

it("offers downloads for types outside the inline list", () => {
  render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: {
      [id]: { ...entry, media_type: "image/png ; charset=utf-8" },
    },
    baseURL: "/attachments",
    fetchAttachment: async () => new Blob(["image"]),
  });
  expect(
    screen.queryByRole("button", { name: "Preview screen.png" }),
  ).toBeNull();
  expect(
    screen.getByRole("button", { name: "Download screen.png" }),
  ).toBeTruthy();
});

it("gives each reference a stable history anchor", () => {
  const { container } = render(IssueAttachments, {
    attachments: { [id]: entry },
    baseURL: "/attachments",
  });
  expect(
    container.querySelector(`[id="kata-attachment-${id}"]`)?.textContent,
  ).toContain("screen.png");
});

const docbankMissing = createRawSnippet(() => ({
  render: () => "<span>Connect here</span>",
}));

it("offers Connect after an upload finds no Docbank, until that file is chosen again", async () => {
  const uploadAttachment = vi
    .fn()
    .mockRejectedValueOnce(
      new Error(
        "docbank_not_configured: run kata docbank setup on the Kata server",
      ),
    )
    .mockResolvedValueOnce(undefined);
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    baseURL: "/attachments",
    uploadAttachment,
    docbankMissing,
  });
  expect(screen.queryByText("Connect here")).toBeNull();
  const input = view.container.querySelector('input[type="file"]')!;
  await fireEvent.change(input, {
    target: { files: [new File(["a"], "a.txt")] },
  });
  await waitFor(() => expect(screen.getByText("Connect here")).toBeTruthy());

  await fireEvent.change(input, {
    target: { files: [new File(["a"], "a.txt")] },
  });
  await waitFor(() => expect(uploadAttachment).toHaveBeenCalledTimes(2));
  await waitFor(() => expect(screen.queryByText(/a\.txt/)).toBeNull());
  expect(screen.queryByText("Connect here")).toBeNull();
});

it("leaves a hub's missing Docbank to its own message", async () => {
  render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    fetchAttachment: async () => {
      throw new Error(
        "docbank_hub_not_configured: run kata docbank setup on the project's root hub",
      );
    },
    docbankMissing,
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() => expect(screen.getByText(/root hub/)).toBeTruthy());
  expect(screen.queryByText("Connect here")).toBeNull();
});

it("keeps Connect when a later file in a batch fails for another reason", async () => {
  const uploadAttachment = vi
    .fn()
    .mockRejectedValueOnce(
      new Error("docbank_not_configured: run kata docbank setup"),
    )
    .mockRejectedValueOnce(
      new Error("invalid_attachment_name: name has a control character"),
    );
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    baseURL: "/attachments",
    uploadAttachment,
    docbankMissing,
  });
  await fireEvent.change(view.container.querySelector('input[type="file"]')!, {
    target: { files: [new File(["a"], "a.txt"), new File(["b"], "b\tc.txt")] },
  });
  await waitFor(() =>
    expect(screen.getByText(/invalid_attachment_name/)).toBeTruthy(),
  );
  expect(screen.getByText("Connect here")).toBeTruthy();
});

it("names a missing Docbank in a sentence with its command as code", async () => {
  const uploadAttachment = vi
    .fn()
    .mockRejectedValueOnce(
      new Error(
        "docbank_not_configured: run `kata docbank setup` on the Kata server",
      ),
    );
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    uploadAttachment,
    fetchAttachment: async () => {
      throw new Error(
        "docbank_hub_not_configured: run `kata docbank setup` on the project's root hub",
      );
    },
  });
  await fireEvent.change(view.container.querySelector('input[type="file"]')!, {
    target: { files: [new File(["a"], "a.txt")] },
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() => expect(screen.getAllByRole("alert")).toHaveLength(2));
  const [local, hub] = screen
    .getAllByRole("alert")
    .map((node) => node.querySelector(".kit-notice__message")!);
  expect(local!.textContent).toBe(
    "a.txt: Kata isn't connected to Docbank. Run kata docbank setup on the Kata server.",
  );
  expect(local!.querySelector("code")?.textContent).toBe("kata docbank setup");
  expect(hub!.textContent).toBe(
    "The project's hub isn't connected to Docbank. Run kata docbank setup on the project's root hub.",
  );
  expect(hub!.querySelector("code")?.textContent).toBe("kata docbank setup");
  expect(view.container.textContent).not.toMatch(/docbank_|`/);
});

it("offers Connect under the file whose preview found no Docbank", async () => {
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    fetchAttachment: async () => {
      throw new Error(
        "docbank_not_configured: run `kata docbank setup` on the Kata server",
      );
    },
    docbankMissing,
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  const connect = await screen.findByText("Connect here");
  const row = view.container.querySelector(`[id="kata-attachment-${id}"]`)!;
  expect(row.contains(connect)).toBe(true);
  const failure = screen.getByText(/isn't connected to Docbank/);
  expect(
    failure.compareDocumentPosition(connect) & Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();
});

it("replaces Docbank failures once Connect reports Docbank connected", async () => {
  const connectable = createRawSnippet((connected: () => () => void) => ({
    render: () => "<button>Connect here</button>",
    setup: (node) => {
      node.addEventListener("click", () => connected()());
    },
  }));
  const uploadAttachment = vi
    .fn()
    .mockRejectedValueOnce(
      new Error(
        "docbank_not_configured: run `kata docbank setup` on the Kata server",
      ),
    );
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    uploadAttachment,
    fetchAttachment: async () => {
      throw new Error(
        "docbank_not_configured: run `kata docbank setup` on the Kata server",
      );
    },
    docbankMissing: connectable,
  });
  await fireEvent.change(view.container.querySelector('input[type="file"]')!, {
    target: { files: [new File(["a"], "a.txt")] },
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() =>
    expect(screen.getAllByText(/isn't connected to Docbank/)).toHaveLength(2),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Connect here" }));
  await waitFor(() =>
    expect(screen.queryByText(/isn't connected to Docbank/)).toBeNull(),
  );
  expect(
    screen.getByText("a.txt: Docbank is connected. Choose the file again."),
  ).toBeTruthy();
  expect(screen.getByText("Docbank is connected. Try again.")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Connect here" })).toBeNull();
});

it("shows a failed upload or preview as an error, and progress as status", async () => {
  let finish = () => {};
  const uploadAttachment = vi
    .fn()
    .mockRejectedValueOnce(
      new Error("invalid_attachment_name: name has a control character"),
    )
    .mockImplementationOnce(
      () => new Promise<void>((resolve) => (finish = resolve)),
    );
  const view = render(IssueAttachments, {
    attachmentsEnabled: true,
    attachments: { [id]: entry },
    baseURL: "/attachments",
    uploadAttachment,
    fetchAttachment: async () => {
      throw new Error(
        "docbank_not_configured: run `kata docbank setup` on the Kata server",
      );
    },
  });
  await fireEvent.change(view.container.querySelector('input[type="file"]')!, {
    target: { files: [new File(["a"], "a\tb.txt"), new File(["c"], "c.txt")] },
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Preview screen.png" }),
  );
  await waitFor(() => expect(screen.getAllByRole("alert")).toHaveLength(2));
  const [upload, preview] = screen.getAllByRole("alert");
  expect(upload!.textContent).toMatch(/invalid_attachment_name/);
  expect(preview!.textContent).toMatch(/isn't connected to Docbank/);
  expect(
    screen.getAllByRole("status").map((node) => node.textContent?.trim()),
  ).toContain("c.txt uploading");
  finish();
});
